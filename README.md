# XcodeQueue

Run builds and tests from several Git worktrees on one Mac. XcodeQueue
keeps a queue per repository, runs each job in a persistent builder and
restores the checkout afterward. Close the app or your terminal and the
worker keeps going.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/queue-dark.png">
  <img src="docs/images/queue-light.png" alt="XcodeQueue on macOS with a live Swift test, two waiting builds and the history of the Atlas project." width="1110">
</picture>

Start with a single dedicated builder. Submit jobs from the terminal or
through Claude Code, Codex CLI or OpenCode. The macOS app shows the current
build, its output, and what is waiting behind it.

| I want to… | Use |
| --- | --- |
| Test the current commit | `xq run -- swift test` |
| [Test edits without committing](#build-current-worktree-edits) | `xq run --snapshot -- swift test` |
| [Use two builders](#run-parallel-builds) | **Set Up → Advanced → Two dedicated**, then submit independent jobs with `--isolated` |
| Follow a build | `xq logs job-1 -f` or select it in the app |
| Find a failure | Filter the sidebar to unsuccessful jobs and press **⌘F** in the output |
| [Connect an agent](#install-agent-integrations) | Choose **My account** in setup or run `xq install --global codex` once |
| Check which queue an agent should use | `xq -C /path/to/build/folder route --json` |

The examples use a Swift package. Replace `swift test` with the command you
normally run. Use `xq help COMMAND` for the options and examples for a command.

## Get started

Clone the repository on macOS. Building from source requires Git and Go 1.26
or later. The app also requires macOS 14 or later and Xcode with Swift 6.

```sh
git clone https://github.com/vapor-pawelw/XcodeQueue.git
cd XcodeQueue
```

### macOS app

```sh
./gui/scripts/build-app.sh release
open gui/build/XcodeQueue.app
```

Choose a Git repository or linked worktree. Select the agents you use.
**My account** covers existing and future worktrees. Only projects with a
registered queue send builds to XcodeQueue. Leave **Use xq in Terminal** on
if you want the command in new Terminal windows. The app and account hooks
each have their own copy. Click **Continue** to review and **Set Up** to apply.
Use **⌘O** to open another project without repeating setup. See the
[macOS guide](gui/README.md) for installation, shortcuts and troubleshooting.

### Command line

From the XcodeQueue source checkout, build the binary and put it on your PATH.

```sh
mkdir -p "$HOME/.local/bin"
go build -o "$HOME/.local/bin/xq" ./cmd/xq
export PATH="$HOME/.local/bin:$PATH"
```

In your project, start from a repository with at least one commit. Choose
the builder that fits the way you work.

- `xq init` creates a dedicated linked worktree at
  `~/.local/share/xcodequeue/builders/<repo-id>`.
- `xq init --builder-pool` registers two persistent dedicated worktrees for
  the same queue. See [parallel builds](#run-parallel-builds).
- `xq init --use-main-worktree` registers the main worktree as the builder.
  Keep that worktree clean while the worker is dispatching jobs. Pause the
  queue and wait for `ready_to_edit` in `xq status --json` before editing there.
  Resume the queue when the worktree is clean and available again.

Run the same setup command again to check an existing registration. The
chosen mode applies to all linked worktrees of that repository.

## Submit and inspect a job

Submit from the task worktree directory where you normally run the project
command. XcodeQueue pins the current local `HEAD` and runs the command from
the equivalent directory in the builder. Staged, unstaged, and untracked
changes are excluded by default. To include edits, use [a snapshot](#build-current-worktree-edits).

```sh
job=$(xq run --wait-timeout 10m --run-timeout 30m -- xcodebuild -scheme 'App Tests' test)
xq status "$job" --json
xq wait "$job" --timeout 2m
xq logs "$job" --tail 80
```

Replace the example scheme and command with your project's normal argv.
`xq run` prints a reference such as `job-12` to stdout and the selected
commit to stderr. Admission returns before the job finishes. Numbers follow
admission order within each repository and carry across linked worktrees,
client sessions, and worker restarts. Repeat an uncertain submission with the
same `--request-id ID` and the same inputs to retrieve its original reference.
Share the reference, repository, and selected commit with the submitting
agent so it can check the same job. In the app, right-click the job and
choose **Copy for Agent** to copy that context without the command or logs.
The CLI also accepts the exact opaque IDs printed by older versions. A client timeout from `xq wait` leaves the job
with the queue.

### Build current worktree edits

Use `--snapshot` to queue the bytes currently on disk for Git-indexed files.
A staged new file is included. When a file has both staged and unstaged edits,
the working file supplies the bytes. A file missing from disk or removed from
the index is excluded. The branch and staging area keep their current state.

```sh
xq run --snapshot -- xcodebuild -scheme 'App Tests' test
xq run --snapshot --include 'App/Local Fixture.json' -- ./scripts/run-tests
```

Repeat `--include PATH` for individual nonignored untracked files or symlinks.
Use literal paths relative to the worktree root, even when submitting from a
subdirectory. Ignored files and unselected untracked files stay out of the
snapshot. The queue pins a synthetic child of the submitting `HEAD` with
XcodeQueue as its author and reports the snapshot commit. Keep the same
`HEAD`, source bytes and command when retrying with the same request ID.
Later edits leave an admitted job's source unchanged. Finish editing the
task worktree before submission so capture can verify a stable set of bytes,
paths and Git refs.

Snapshot submissions require a task worktree separate from every registered
builder. Snapshot capture refuses sparse index entries, conflicts, populated
or changed submodules, unsupported checkout conversions, and Git ref
backends other than the files backend. The worker isolates snapshot checkout
from external Git filters and checks the final tree after LFS preflight.
It verifies ordinary files and unselected LFS pointers against the Git tree
and selected materialized assets against their pinned payload digests. It
also checks that tracked paths removed by the snapshot are still absent.
Commit new or changed LFS inputs and submit with the default `xq run`
workflow.

Ordinary HEAD submissions keep the existing single-builder or pool format.
The first snapshot upgrades the queue to v3 while holding the existing worker
lock and hands the lock to the upgraded worker. Finish all in-flight
submissions from older clients before upgrading. An older client can pin
a commit just before the format changes and leave the pin behind when it
can no longer read the queue to reconcile admission. XcodeQueue preserves
those refs for inspection.

A current idle worker can hand the queue over for an upgrade. If a busy
or older worker cannot yield, pause dispatch, let active jobs finish, then
retry when it has exited. Use the upgraded `xq` for all clients and resume
when ready. Older clients reject v3 even for status requests. An interrupted
activation may leave an admitted job waiting. Keep its reference, inspect
`xq doctor` and use `xq resume` to restart dispatch when the queue is healthy.

### Queue controls

| Command | Effect |
| --- | --- |
| `xq status --history-limit 20` | Show every active and queued job plus 20 completed jobs. Use zero for live jobs only. |
| `xq cancel job-12 --if-queued` | Remove a waiting job. If it has started, leave it running. |
| `xq cancel job-12` | Cancel a queued job or request that an active job stop. |
| `xq pause` | Let running jobs finish and stop dispatching new ones. |
| `xq pause --abort --if-active job-12` | Pause and stop this job in one operation if it is still active and cancellable. |
| `xq resume` | Resume dispatch. Resuming an empty, healthy queue leaves startup to the next submission. |
| `xq doctor` | Inspect builder health and recovery diagnostics. |
| `xq recheck job-12 --if-block TOKEN` | Ask XQ to verify one successful job that left processes behind. Use the command from `xq status job-12`. |
| `xq recover` | Recheck an interrupted or blocked queue after addressing the problem. An unpaused queue can start waiting jobs. |

For a delayed pause or resume, take the `queue_token` from `xq status --json`
when displaying the queue. Pass it to `xq pause --if-queue TOKEN` or
`xq resume --if-queue TOKEN`. A changed queue causes a refusal, so refresh
the selection before retrying. All linked worktrees share the same token.

For automation, `xq status JOB --json` returns a `control_token` for a live
job. Pass it as `--if-job TOKEN` to `cancel` or to `pause --abort --if-active JOB`
to bind the action to the same repository and admission. See
[guarded cancellation](docs/work-items/42-queued-cancellation.md).

`--wait-timeout` limits time spent queued. A running worker enforces waiting
deadlines even when dispatch is paused or a builder is blocked.
`--run-timeout` limits execution after launch. A timeout passed to
`xq wait` only stops that client from waiting. Inside a queued wrapper,
invoke the program directly. `xq run` rejects nested submissions.

The worker starts with its activator's environment. A later client cannot
change a live worker's `PATH` or `DEVELOPER_DIR`. For a job that needs a
specific toolchain, pass it explicitly, for example
`xq run -- /usr/bin/env DEVELOPER_DIR=/Applications/Xcode.app/Contents/Developer /usr/bin/xcodebuild -version`.
See [how the worker chooses its tools](docs/work-items/38-resume-environment.md).

### A job succeeded but the builder stayed blocked

The exit code describes the command. XQ also checks whether anything is
still using the checkout. It gives short-lived helpers a brief chance to
exit. For a completed Bazel, Bazelisk or Steve command, XQ asks each
identified Bazel server in the builder for its PID under Bazel's own
command lock. This works with `--noidle_server_tasks` and keeps the JVM
warm. A busy server gets one more check after 250 ms, with the slot held.
The check can update Bazel's own command log. Use `xq logs JOB` for the
original command's output.

Older versions could report `tool_activity_unverified` after a successful
test if XQ stopped a helper that outlived the test command. **Use the
updated `xq` for both status and recheck.** It can verify an existing block
without rerunning the test. In this case it needs to find an idle Bazel
server that was already running when the command finished.

1. Run `xq doctor` from the affected repository. Use the job reference it
   reports, such as `job-12`. Process IDs are separate.
2. Run `xq status job-12` and check its source, commit and command.
3. If it offers `xq recheck`, run the printed command once. XQ checks the
   exact block, processes and checkout before restoring that slot. It keeps
   a manual pause in place. Waiting jobs can start on an unpaused queue.

If verification fails, keep the builder untouched and review the diagnostic.
An interrupted build, a busy or unrecognized server, another surviving helper
or a tracked edit can still prevent restoration. See the
[Bazel checks and their limits](docs/validation/target-mac.md#persistent-bazel-servers).

## Run parallel builds

For a new queue, choose **Advanced → Two dedicated** in setup or run
`xq init --builder-pool`. For an existing dedicated builder, pause the queue
and wait for **Safe to edit**. Choose **Add a second builder** in setup or
run `xq init --builder-pool --if-paused-single`. Confirm that both slots
are healthy in `xq status`, then use `xq resume`. A busy or incompatible
worker may need to finish before the upgrade can proceed.

The original builder, history, job references, logs, pending work and pause
setting carry over. The new linked worktree is a sibling with a `-2` suffix.
The pool supports two dedicated slots. Pool state uses version 2 until a
snapshot upgrades it to version 3. Use the updated CLI and app together.

The worker claims jobs in FIFO order. An ordinary `xq run` has the pool to
itself, including staging and restoration. An exclusive job at the queue
head waits for active jobs to finish and holds back the jobs behind it.
`xq run --isolated` asserts that the entire command, including scripts and
subprocesses, can overlap. Use it for jobs that confine writes to their own
builder and outputs, have no shared mutable resources or unverified daemons,
and use neither simulators nor physical devices. Shell commands with unknown
side effects, simulator tests, device operations, and builds using shared
output paths should use ordinary `xq run`.

The worker sets `XQ_BUILDER_SLOT` (`slot-1` or `slot-2`),
`XQ_BUILDER_ROOT`, and `XQ_SLOT_OUTPUT_DIR` on every pool job. For a macOS
scheme whose build scripts and dependencies satisfy the isolation contract,
give Xcode separate DerivedData and Swift package checkouts.

```sh
xq run --isolated -- /bin/sh -c '
  exec xcodebuild -project App.xcodeproj -scheme App \
    -destination "generic/platform=macOS" \
    -derivedDataPath "$XQ_SLOT_OUTPUT_DIR/DerivedData" \
    -clonedSourcePackagesDirPath "$XQ_SLOT_OUTPUT_DIR/SourcePackages" \
    -disablePackageRepositoryCache CODE_SIGNING_ALLOWED=NO build
'
```

**Bazel output bases.** Bazel normally chooses a separate output base
for each workspace. Keep that default if it works for your build. A wrapper
that sets a fixed path can instead use `"$XQ_BAZEL_OUTPUT_BASE"` inside the
job. XQ supplies a stable path per builder, including for a single builder
that later becomes slot 1. The path is outside the automatic cleanup
inventory. For example, in a repository with one Bazel workspace:

```sh
xq run -- /bin/sh -c 'exec bazel --output_base="$XQ_BAZEL_OUTPUT_BASE" build //App:App'
```

Give each nested workspace its own subdirectory if you override the base.
XQ leaves the submitted flags, Steve configuration and `.bazelrc` in place.
Use `--isolated` only if all other mutable resources are separate too.

`xq status` and the app show each slot and its active job. Queue JSON v2
exposes `builders` and `active_job_ids`. Individual job JSON stays at v1.
Plain pause holds dispatch globally. When multiple jobs are active, pass
`--if-active JOB` to `xq pause --abort` to target the intended job. A
quarantined checkout with verified process termination can leave its peer
available. Unverified build or Git activity holds dispatch until it can be
verified. If a surviving Git operation leaves checkout changes after it stops,
`xq recover` preserves those changes and keeps the affected checkout blocked.
Wait for `ready_to_edit` to be true for the paused pool before editing any
builder worktree.

See [how to measure two builds on your Mac](docs/validation/parallel-xcode.md)
and [how to compare your own project](docs/work-items/28-builder-pool.md#target-mac-benchmark).

## Install agent integrations

Choose **My account** in the app or run the command below once, from any
folder. Replace `codex` with `claude`, `opencode` or `all` as needed.

```sh
xq install --global codex
xq agents
```

This installs a skill and a hook or plugin in your user settings. Each
agent uses a shared copy of `xq` at `~/.local/share/xcodequeue/agents/xq`.
No project files or shell startup files are changed. `xq agents` checks the
files against the current binary. After upgrading, repeat the install command
to update the helper and any unmodified integration files.

The updated skill lets an agent request one recheck of its own successful
job using `job.recheck_token` from `xq status JOB --json`. XQ decides whether
to release the checkout. The skill leaves queue-wide recovery, stopping a
daemon and changing the pause state to the operator.

| Client | After installation |
| --- | --- |
| [Codex CLI](integrations/codex/README.md) | Restart Codex in a trusted project. Use `/hooks` to review and trust the user `PreToolUse` entry. |
| [Claude Code](integrations/claude/README.md) | Restart Claude Code and review the Bash `PreToolUse` entry in `/hooks`. Workspace trust still applies. |
| [OpenCode](integrations/opencode/README.md) | Review the user plugin and restart OpenCode. |

### Which project gets the build?

The agent checks the **directory where the build will run**. That can be a
different project from the one open in the app or the agent's starting folder.

```sh
xq -C "/path/to/task/App" route --json
```

- **`queue`** means the Git repository is registered. All its linked
  worktrees share the queue. Submit with the same directory, for example
  `xq -C "/path/to/task/App" run --snapshot -- swift test`. The job uses
  the task checkout's inputs and runs in `App` in the builder. Omit
  `--snapshot` to build the local commit.
- **`direct`** means the agent can run its original command with the normal
  client permissions. An independent clone has its own registration. Folders
  outside Git and unregistered repositories use this path.
- **An error** means the agent should report the problem. A pause, a blocked
  builder, a failed submission or a wait timeout never authorizes a second build.

Hooks stop supported direct builds in registered projects and explain where
to resubmit them. They never run a command on the agent's behalf. An explicit
`xq run` always requires a queue. See [supported commands and shell syntax](internal/classifier/README.md)
and [how to check or remove an integration](docs/validation/agent-routing.md).

For project files instead, choose **This worktree** or run `xq install codex`
in that checkout. This older mode needs `xq` on the hook PATH. A different
worktree may need its own files.

### Move an existing project hook to your account

If OpenCode reports `XcodeQueue hook error: cannot run xq` even for
`git status`, it may be loading an older project plugin. Open that worktree
in the updated app. Click **Review…** or open **More → Set Up Queue and Agents…**.
Under **My account**,
select **Move to account** for OpenCode. If the account files already match,
choose **Remove project copy**. Click **Continue**, review the paths, click
**Set Up**, then restart OpenCode.

You can also review the changes from the affected checkout in Terminal.
Use the token printed for the client you want to move.

```sh
xq agents --worktree
xq install --global opencode --migrate-worktree TOKEN
```

The move backs up the selected XcodeQueue files, verifies the account
installation, then removes only the reviewed project integration. Tracked
changes appear in Git. Other worktrees keep their own project files. A plain
`xq install --global` leaves every project copy in place, so both hooks may
run. See [migration and recovery](docs/validation/agent-routing.md#move-a-project-integration)
for backup paths and how to proceed without `xq` on PATH.

## State, logs, and cleanup

Each queue's state lives in `~/.local/state/xcodequeue/<repo-id>`.
`xq init` prints the path. It contains registration and job state, the
detached worker's `worker.log`, and bounded job output in
`logs/<stored-job-id>.log` and its rotated segment. Use `xq logs JOB` to read
output by its public reference. Build output can contain sensitive data.

Use `xq logs JOB --tail 80 --follow` (or `-f`) for live output. The initial
tail defaults to 100 lines and is capped at 1 MiB. You can attach while a
job is queued. New bytes stream through the final output, even without a
newline. A job cancelled before launch produces an empty stream. Ctrl-C
stops only the reader. If rotation makes a gap possible, `xq` warns on
stderr, continues with retained output, and exits nonzero. Use `xq wait JOB`
to check whether the job succeeded.

By default the worker checks all Git LFS paths in the submitted commit
against the local object store. To select a subset, put one repo-relative
path per line in the queue state's `lfs-required-paths` file. Blank lines
and lines starting with `#` are ignored. An existing list with zero paths
skips the LFS check.
[Benchmark your build's queue and LFS timings](docs/validation/lfs-benchmark.md).

Large LFS failures show a sample and a total. The diagnostic points to a
[private report](docs/work-items/32-large-diagnostics.md) in the queue
directory with the remaining records. These local reports can contain paths
and error messages and have no automatic expiry.

### Reclaim build outputs

Pause dispatch and wait for an idle, verified dedicated builder or pool.
The app's **Clean Builder…** or **Clean Builders…** action previews the
paths and estimated space. In Terminal, run `xq clean --json` and inspect the
entries. Pass the returned `preview_token` to
`xq clean --apply --if-preview TOKEN --json` to apply the reviewed plan.
If the inventory changes, review it again. A plain `--apply` uses the
current inventory without checking an earlier preview.

The worker registers new pool output directories when it creates them.
Older or manually created directories need an explicit inventory. All
contents of a registered directory are disposable. Keep personal files,
Git checkouts and shared caches outside those directories. Nested Git
metadata prevents cleanup. See [cleanup and ownership](internal/cleanup/README.md).

## Development

With full Xcode, Go, Python 3 and Node.js installed, run
[`./scripts/check.sh`](scripts/check.sh) from a full clone. It runs Go vet,
the Go and adapter tests, the [end-to-end suite](tests/e2e/README.md) and
the Swift tests against the current and older CLIs. Add `--race` to enable
the Go race detector, including in the CLI used by end-to-end tests.
Use `./scripts/check.sh --swift-only` to repeat just the Swift suite with
fresh builds of the current and available older CLIs.
The checks use temporary repositories and require no Accessibility access.
Use `go test ./...` for just the Go suite.
Set `XQ_TEST_BAZEL` to an absolute path to a local macOS Bazel binary to
include the [persistent server tests](docs/validation/target-mac.md#persistent-bazel-servers).

The [GUI guide](gui/README.md) covers native window tests.
[Try parallel Xcode builds](docs/validation/parallel-xcode.md) in a disposable
project to verify snapshots, Git LFS and both dedicated builder configurations.
The [macOS test results](docs/validation/desktop-and-pool.md) include timings,
large-queue measurements and the limits of these fixtures.

### Acceptance test controls

Run acceptance fixtures with a disposable `HOME`, Git repository, and build
cache. Set the following variables before starting a fresh worker. The
detached worker inherits its activator's settings and reads them at startup.

| Variable | Worker behavior |
| --- | --- |
| `XQ_TEST_BARRIER_DIR` | Absolute path to a fixture directory. Create `hold-claimed`, `hold-staged`, `hold-launch`, or `hold-restore` before the job reaches that checkpoint. The worker writes `reached-<checkpoint>-<stored-job-id>` and waits for the hold file to disappear. Cancellation releases a hold except during restore. |
| `XQ_TEST_POLL_INTERVAL` | Override the idle queue poll interval. Default 1s. |
| `XQ_TEST_CANCEL_POLL_INTERVAL` | Override the cancellation and output poll interval. Default 200ms. |
| `XQ_TEST_RECHECK_INTERVAL` | Override the busy builder recheck interval. Default 5s. |
| `XQ_TEST_IDLE_TIMEOUT` | Override the idle worker linger time. Default 30s. |

Timing overrides accept positive Go durations such as `50ms`. With a race
build, set `GORACE=atexit_sleep_ms=0` to avoid its default exit delay. The
[runner handoff](internal/runner/README.md) describes worker death and ref
release checks.

## License

XcodeQueue is licensed under the [MIT License](LICENSE).
