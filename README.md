# XcodeQueue

XcodeQueue is a local build queue for macOS. Multiple Git worktrees share a
queue for builds, tests, project generation, and launches. Each job runs
against a pinned local commit. A detached worker claims jobs in submission
order, captures output, and restores each builder's original checkout. The
default is one builder. An optional dedicated pool can overlap isolated jobs.

Use the native macOS app to set up a repository and manage its queue, or run
the `xq` CLI directly. XcodeQueue includes project-local integrations for
Claude Code, Codex CLI, and OpenCode.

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

Choose your project repository or worktree and review the setup. The app
uses its bundled `xq` and can install a copy for new Terminal windows and
install the integrations for the agents you select.
[App build and setup details](gui/README.md)

### Command line

From the XcodeQueue source checkout, build the binary and put it on the PATH
used by your shell and agent clients.

```sh
mkdir -p "$HOME/.local/bin"
go build -o "$HOME/.local/bin/xq" ./cmd/xq
export PATH="$HOME/.local/bin:$PATH"
```

In the project repository, commit the source you want to build and choose a
builder mode.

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
changes are excluded. The commit can be local.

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
agent so it can check the same job. The CLI also accepts the exact opaque IDs
printed by older versions. A client timeout from `xq wait` leaves the job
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

If a worker still owns the queue, use the upgraded `xq pause`, let active jobs
finish or cancel them through `xq cancel`, and wait for the worker to exit
before retrying the snapshot. A paused worker continues enforcing queued wait deadlines. If a
lease or builder block remains after the worker exits, use the upgraded
`xq recover` before retrying. Resume with the upgraded `xq resume` when
ready to dispatch. Older clients reject v3 even for status requests.
Concurrent activation waits for worker startup to finish and reports an
error if the wait expires. If admission succeeds but worker startup fails,
keep the job reference and run the upgraded `xq resume`.
For an uncertain admission, retry with the same request ID and snapshot inputs.

### Queue controls

`--wait-timeout` caps the time spent queued. A running worker records the
expired job even while another job holds the builder. If a builder block has
stopped the worker, it checks waiting deadlines when dispatch resumes.
Inside a queued wrapper, invoke the needed program directly. `xq run`
rejects nested submissions when `XQ_JOB_ID` is nonempty.

`xq status` shows the queue. `xq cancel JOB` requests job cancellation.
`xq pause` holds the next dispatch and `xq pause --abort` also requests
cancellation of the current job. `xq resume` enables dispatch again.
Use `xq pause --abort --if-active JOB` to apply both changes only if that job
is still active and cancellable.
If the builder becomes blocked, inspect `xq doctor` and use `xq recover`
once the checkout and process state can be verified safe.

## Run parallel builds

Enable the pool in a new repository with `xq init --builder-pool`. To upgrade
an existing dedicated queue, run `xq pause`, wait for `ready_to_edit` and
the worker to exit, then run `xq init --builder-pool` followed by `xq resume`.
If a worker still owns the queue, setup refuses and you can retry after it exits. The first worktree and its
queue history, references, logs, pending jobs and pause setting carry over.
The second linked worktree is a sibling with a `-2` suffix. The pool supports
two slots and a dedicated registration. Use a pool-aware CLI and GUI after
upgrading. A pool uses state version 2 until a snapshot requires version 3.
Older CLIs refuse to open versions they cannot read.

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

`xq status` and the app show each slot and its active job. Queue JSON v2
exposes `builders` and `active_job_ids`. Individual job JSON stays at v1.
Plain pause holds dispatch globally. When multiple jobs are active, pass
`--if-active JOB` to `xq pause --abort` to target the intended job. A
quarantined checkout with verified process termination can leave its peer
available. Unverified build or Git activity holds dispatch until it can be
verified. If a surviving Git operation leaves checkout changes after it stops,
`xq recover` preserves those changes and keeps the affected checkout blocked. Do not edit builder worktrees until
`ready_to_edit` is true for the paused pool.

Optional cleanup inventory entries named `slot-1` and `slot-2` let
`xq clean` reclaim these output directories under a lease for the entire pool.
See the [builder pool benchmark recipe](docs/work-items/28-builder-pool.md#target-mac-benchmark).

## Install agent integrations

From the worktree where the client starts, run
`xq install <claude|codex|opencode|all>`. Setup can happen before
`xq init`. Registration enables command classification for the repository,
including its linked worktrees. Install or check out the integration files in
each worktree where you start a client. The binary includes the shared skill,
hook adapters, and an optional template for your repository instructions.

| Client | Hook coverage and setup |
| --- | --- |
| [Claude Code](integrations/claude/README.md) | Bash `PreToolUse`, targeting 2.1.330. Review and trust project hooks. The adapter needs `jq` or macOS `plutil`. |
| [Codex CLI](integrations/codex/README.md) | Local shell `PreToolUse`, targeting 0.171.0. Use `/hooks` to review and trust the hook. The adapter needs Git and Python 3. |
| [OpenCode](integrations/opencode/README.md) | V1 Bash on 1.18.29 or later V1, and the documented V2 shell hook. Review the project plugin and restart OpenCode. |

Supported direct build, test, generation, and launch commands get an
`xq run` hint. See the [classifier coverage](internal/classifier/README.md)
for supported tools, repository script rules, and shell syntax. The
[macOS validation report](docs/validation/target-mac.md) records the surrogate
runs and pending live-client checks.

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

Run `xq pause` and wait for an idle, verified dedicated builder before running
`xq clean --json` to preview queue-owned outputs. With `--apply`, cleanup takes
a maintenance lease and rechecks the inventory before deleting its current
outputs.
[Cleanup inventory](internal/cleanup/README.md)

## Development

With full Xcode, Go, Python 3 and Node.js installed, run
[`./scripts/check.sh`](scripts/check.sh) from a full clone. It runs Go vet,
the Go and adapter tests, the [end-to-end suite](tests/e2e/README.md) and
the Swift tests against the current and older CLIs. Add `--race` to enable
the Go race detector, including in the CLI used by end-to-end tests.
The checks use temporary repositories and require no Accessibility access.
Use `go test ./...` for just the Go suite.

The [GUI guide](gui/README.md) covers native window tests.
[Try parallel Xcode builds](docs/validation/parallel-xcode.md) in a disposable
project to verify snapshots, Git LFS and both dedicated builder configurations.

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
