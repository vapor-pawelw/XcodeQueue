# XcodeQueue

**One local build queue for `xcodebuild` and Bazel on macOS.**

Start an iOS build from one Git worktree. Let a coding agent request tests
from another. Keep editing in both while XcodeQueue runs the jobs in a
dedicated checkout on your Mac.

[Get started](#get-started) · [Queue a build](#submit-and-inspect-a-job) · [Connect an agent](#install-agent-integrations) · [Run parallel builds](#run-parallel-builds) · [Documentation](docs/README.md)

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/queue-dark.png">
  <img src="docs/images/queue-light.png" alt="Atlas shows live output for Test saved routes offline and its Git branch. Two jobs are waiting above the completed builds." width="1056">
</picture>

- **Keep your build commands.** Xcode projects work with `xcodebuild` alone.
  Bazel is optional. If you use both tools, they share the same queue and
  history. XcodeQueue can keep a verified idle Bazel server warm between jobs.
- **Test changes before you commit.** [Capture a snapshot](#build-current-worktree-edits)
  of your edits, then keep working. Later edits won't change the queued build.
- **Share the queue with your agents.** Claude Code, Codex CLI and OpenCode
  can submit from any linked worktree. See [what each run was for](#name-a-job)
  and find earlier attempts on the same branch.
- **Close Terminal and come back later.** A background worker runs the queue
  even when the app is closed. Follow a live log or [jump to a failed test](#find-a-failed-test).
- **Choose when to run in parallel.** Jobs run one at a time by default.
  Add a second builder and mark independent builds with `--isolated`.
  Leave simulator and device jobs on the default setting.

## Get started

Choose the macOS app or the command line. Both use the same local queue.
To build from source, install Git and Go 1.26 or later on your Mac.
The app also requires macOS 14 or later and Xcode with Swift 6.

```sh
git clone https://github.com/vapor-pawelw/XcodeQueue.git
cd XcodeQueue
```

### macOS app

```sh
./gui/scripts/build-app.sh release
open gui/build/XcodeQueue.app
```

1. Choose a repository or linked worktree with at least one commit.
   Keep the default dedicated builder to leave your working files alone.
2. Select any [agent integrations](#install-agent-integrations) you want.
   Leave **Use xq in Terminal** on to run `xq` in new Terminal windows.
3. Click **Continue** to review the plan, then **Set Up** to apply it.
   Open a new Terminal window in your project to [submit a job](#submit-and-inspect-a-job).

Use **⌘O** to open another project without repeating setup. If a queue
gets stuck, [copy a diagnostic report](#share-a-queue-diagnostic-report) from
the app. See the [macOS guide](gui/README.md) for installation and shortcuts.

### Command line

From the XcodeQueue source checkout, build the binary and put it on your PATH.

```sh
mkdir -p "$HOME/.local/bin"
go build -o "$HOME/.local/bin/xq" ./cmd/xq
export PATH="$HOME/.local/bin:$PATH"
```

Switch to your project, which needs at least one commit. Initialize the
queue once for all its linked worktrees.

```sh
cd /path/to/your/project
xq init
```

`xq init` creates a dedicated builder. You can also [use two builders](#run-parallel-builds)
or [choose the main worktree](#builder-options) during setup.

## Submit and inspect a job

In the worktree and directory where you normally build, prefix your command
with `xq run --`. Pick the example that fits your project and substitute your
scheme, destination or target.

```sh
xq run -- xcodebuild -scheme Atlas -destination 'generic/platform=iOS' build
xq run -- bazel test //Search:Tests
xq run -- swift test
```

Each submission returns a reference such as `job-1`. Use it from any
linked worktree of the same repository to follow the build.

```sh
xq status
xq logs job-1 -f
xq wait job-1
```

**Ctrl-C** stops the log reader and leaves the job running. `xq wait`
reports the result. See [queue controls](#queue-controls) to pause, resume
or cancel work. Use `xq help COMMAND` for options and examples.

By default, XcodeQueue builds your local `HEAD`. It pins that commit, runs
the command in the equivalent directory in the builder and restores the
checkout afterward. Staged, unstaged and untracked changes stay out of the
build unless you [request a snapshot](#build-current-worktree-edits).

### Name a job

When several agents run the same command, give each run a title of up to
four words. Add a description if the run needs more context. Both fields
are optional and go before `--`.

```sh
xq run --title "Test saved routes offline" \
  --description "Check that saved trips still open after the network drops." \
  -- xcodebuild -scheme Atlas -destination 'platform=macOS' test
```

The app shows the title first and the Git branch underneath in active jobs,
the queue and history. Without a title, the branch comes first. Longer titles
show their first four words, with the full title available on hover.
**Job Details** shows the Git branch, commit and complete command.

The updated app applies this display to existing jobs automatically. If you
use an agent, [update its integration](#install-agent-integrations) and restart
the client so it picks up the new title guidance.

The CLI accepts one line per field, up to 120 characters for the title and
320 for the description. Keep sensitive data out of them. The full values
appear in local history, `xq status` and `xq wait`. Existing callers can
still submit `--branch-label` metadata of up to 80 characters. Reusing a
request ID for the same work keeps the original metadata.

### Build current worktree edits

Use `--snapshot` to test your saved changes without committing or changing
the staging area. It includes tracked files and newly staged files as they
are on disk, even if you edited them again after staging. Files deleted
from disk or removed from the index stay out of the snapshot.

```sh
xq run --snapshot -- xcodebuild -scheme Atlas -destination 'platform=macOS' test
xq run --snapshot --include 'App/Local Fixture.json' -- ./scripts/run-tests
```

Repeat `--include PATH` for individual nonignored untracked files or symlinks.
Use literal paths relative to the worktree root, even when submitting from a
subdirectory. Ignored files and unselected untracked files stay out of the
snapshot. Let capture finish before editing again. Once you have the job
reference, you can keep working without affecting that build.

Before the first snapshot on an existing queue, check the
[input limits and upgrade notes](#snapshot-checks-and-upgrades).

### Build a generated Xcode project

If a project needs generated files, use its existing wrapper to prepare
them and run `xcodebuild` **in the same queued job**. For example, if
the repository has a script that performs both steps, submit it directly.

```sh
xq run -- ./scripts/generate-and-build
```

In particular, Xcode needs the [input and output lists for script phases](https://developer.apple.com/documentation/xcode/running-custom-scripts-during-a-build)
when it plans the build. If the log says it cannot load a `.xcfilelist`,
check the resolved path, the pinned files and the project's generator.
An ignored list in your editing worktree stays there even with `--snapshot`.
Separate jobs may run on different builders. Empty placeholder lists can
hide missing dependencies.

### Follow a branch

History starts in reverse submission order. Open **Branches** beside the
search field to filter by a recent branch, or right-click any job and
choose **Filter by This Branch**. This keeps the timeline intact.

To review one task at a time, turn on **Group History by Branch** in
the same menu. The branch with the most recent completed submission
comes first, with its newest jobs at the top. Each group shows the Git
branch name in its header. Active builds stay visible and waiting jobs
keep their queue order.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/branches-dark.png">
  <img src="docs/images/branches-light.png" alt="Four jobs grouped under feature/ATL-1032-offline-saved-routes, with the successful Verify the distance fix selected." width="1056">
</picture>

### Find a failed test

Search the sidebar by title, description, Git branch, saved branch label, command,
commit or job reference. Use the filter to show unsuccessful jobs while
keeping active builds in view.
Select a failure and press **⌘F** to search its output. **⌘G** jumps to
the next match.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/find-dark.png">
  <img src="docs/images/find-light.png" alt="Find highlights the first of two failed expectations in Test distance rounding while the next Xcode test runs." width="1056">
</picture>

Find starts with the latest 200 lines. Choose **Up to 200 lines** in
the output header to load up to 2,000 or 10,000 lines. Each read is
[limited to 1 MiB](docs/work-items/48-output-depth.md).

To hand off the failure, right-click the job and choose **Copy for Agent**.
It copies the job reference and source context without the command or logs.

## Install agent integrations

Choose **My account** to connect Claude Code, Codex CLI or OpenCode once
for existing and future worktrees. Only repositories with a registered
queue use XcodeQueue. Other projects keep their usual build commands.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/setup-dark.png">
  <img src="docs/images/setup-light.png" alt="Atlas setup with My account selected, Claude Code, Codex CLI and OpenCode enabled, and Use xq in Terminal turned on." width="880">
</picture>

You can also install from any folder in Terminal. Replace `codex` with
`claude`, `opencode` or `all` as needed.

```sh
xq install --global codex
xq agents
```

This installs a skill and a hook or plugin in your user settings. Each
agent uses a shared copy of `xq` at `~/.local/share/xcodequeue/agents/xq`.
No project files or shell startup files are changed. `xq agents` checks the
files against the current binary. After upgrading, repeat the install command
to update the helper and any unmodified integration files.

An agent can request one initial recheck of its own completed job using
`job.recheck_token` from `xq status JOB --json`. This includes a normal
failure with `escaped_processes` and [builds that use Bazel through
Xcode or a project script](#when-xcode-runs-bazel). A failure stays failed.
If new evidence confirms that the original Bazel server has exited,
the skill allows [one targeted follow-up](#after-a-live-server-exits).
If the client file changed after exit, both the account and project skills
require an original worker record and a matching retirement report.
Updating the helper does not reset the attempt limit.
XQ verifies the checkout before releasing it. Queue-wide recovery, stopping
a daemon and changing the pause state remain operator actions.

| Client | After installation |
| --- | --- |
| [Codex CLI](integrations/codex/README.md) | Restart Codex in a trusted project. Use `/hooks` to review and trust the user `PreToolUse` entry. |
| [Claude Code](integrations/claude/README.md) | Restart Claude Code and review the Bash `PreToolUse` entry in `/hooks`. Workspace trust still applies. |
| [OpenCode](integrations/opencode/README.md) | Review the user plugin and restart OpenCode. |

### Starting a new agent task

If your agent starts in a linked worktree, **keep using it**. This applies
even in a subdirectory or with detached HEAD. A reviewer can inspect that
same checkout. Keep source edits out of the builder paths listed by
`xq status --history-limit 0`.

For example, two agents editing unrelated features can each use a task
branch in a separate linked worktree. Create one only if the task still
needs its own checkout. Both worktrees share the queue and account
integration, so there is no need to repeat setup. Builds still run one
at a time unless they meet the [parallel build requirements](#run-parallel-builds).

### Use your own project skills

Keep project rules in a separate skill with its own name, such as
`atlas-build`. Leave the installed `xcodequeue/SKILL.md` unchanged so
the installer can update it. If you already customized it, back up your
copy and move the project-specific instructions to the other skill before
reinstalling.

The XQ skill asks agents to use your tools, wrappers, arguments and
simulator. Compatible instructions need no warning. If two skills give
incompatible workflow advice, the agent should follow the other skill on
that point and explain the choice once per task. To acknowledge an
intentional difference, put a line like this in **the other skill**.

```text
XQ-Override job-title = Write job titles in English even when the conversation is in Polish.
```

This is an instruction for the agent. Only the matching advisory is
suppressed. Hook decisions, permissions, routing and build errors are
unaffected. XQ does not parse the other skill's contents.

For example, a project can use a simulator prepared with
[SimSlim](https://github.com/MobAI-App/simslim#usage) without an override.
Have the project skill choose the device, verify the required services
and pass the UDID in the command. The submitting shell expands `$UDID`
before XQ stores the arguments. A running worker does not inherit new
shell variables.

```sh
xq run -- xcodebuild test -scheme Atlas \
  -destination "platform=iOS Simulator,id=$UDID" -parallel-testing-enabled NO
```

Use ordinary queue jobs for simulator tests. Disabling parallel testing
here keeps Xcode from dispatching the suite to separate testing clones.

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

## Run parallel builds

Add a second dedicated builder to run independent jobs side by side.
Here, Bazel and Xcode are testing two branches at once. A Swift release
build waits for both builders to finish.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/pool-dark.png">
  <img src="docs/images/pool-light.png" alt="The builder pool runs Xcode tests in slot 1 and Bazel tests in slot 2. A Swift release build waits in the queue." width="1056">
</picture>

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
inventory. For a repository with one Bazel workspace, use the following command.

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

## Queue reference

### Builder options

Choose the builder when you register a repository. The choice applies to
all its linked worktrees. Repeat the same setup command to check an existing
registration.

- `xq init` creates a dedicated linked worktree at
  `~/.local/share/xcodequeue/builders/<repo-id>`.
- `xq init --builder-pool` registers two persistent dedicated worktrees for
  the same queue. See [parallel builds](#run-parallel-builds).
- `xq init --use-main-worktree` registers the main worktree as the builder.
  Keep that worktree clean while the worker is dispatching jobs. Pause the
  queue and wait for `ready_to_edit` in `xq status --json` before editing there.
  Resume the queue when the worktree is clean and available again.

### When a job reports `builder_busy`

XQ stopped before running the command to protect files in the builder.
A single builder keeps the job in line and retries every five seconds while
dispatch is enabled. Its wait deadline still applies. Check `xq status JOB`
before submitting another copy.

On a case-insensitive volume a commit can rename `Icons/star.imageset` to
`Icons/Star.imageset`. XQ checks the removed and added Git paths and verifies
that both spellings refer to the same single-link file. This also covers
snapshots and restoration when other files keep the old directory in place.
Leave tracked asset files in the builder.

If an older worker is already retrying a case-only rename, follow the
[worker update steps](#resume-after-updating-xq) to keep the original job.

For an actual conflict, inspect the exact path in the builder's Git index
with `git -C "$BUILDER" ls-files -- ":(icase,literal)$RELATIVE_PATH"`.
Before editing the builder, run `xq pause` and wait for `ready_to_edit` in
`xq status --json`. Back up local changes. If you confirm a separate untracked
or ignored file is in the way, move only that file outside the checkout.
Resume with `xq resume` when the builder is ready. Avoid blanket cleanup
and forced checkouts.

### Job references and retries

Save the reference printed by `xq run` to check or follow a specific job
from a script.

```sh
job=$(xq run --wait-timeout 10m --run-timeout 30m -- \
  xcodebuild -scheme Atlas -destination 'platform=macOS' test)
xq status "$job" --json
xq wait "$job" --timeout 2m
xq logs "$job" --tail 80
```

`xq run` prints a reference such as `job-12` to stdout and the selected
commit to stderr. Admission returns before the job finishes. Numbers follow
admission order within each repository and carry across linked worktrees,
client sessions, and worker restarts. Repeat an uncertain submission with the
same `--request-id ID` and the same inputs to retrieve its original reference.

The CLI also accepts the exact opaque IDs printed by older versions.

### Queue controls

**Can I run the next test?** Check `xq status --history-limit 0` in the
task worktree. If **Job dispatch** is **enabled**, submit the next needed
job with `xq run`. First check whether that job is already waiting or
active. A busy builder can take it later. **Ready to edit** applies only
to manual changes in the builder. It is always false while unpaused,
even on a healthy, idle queue.

Both `xq status --json` and `xq doctor --json` report `dispatch_state` for
a readable queue. A degraded pool can still dispatch on a healthy slot.

| `dispatch_state` | What happens to queued jobs |
| --- | --- |
| `enabled` | Jobs can start in order as compatible slots become available. |
| `paused` | Waiting jobs stay queued until the operator resumes dispatch. |
| `maintenance` | Dispatch waits for maintenance or pool setup to finish. |
| `blocked` | No builder can dispatch. Inspect the current block with `xq doctor`. |

Wait deadlines continue to apply. With older helpers that omit the field,
a successful `xq doctor --json` with `builder.health=healthy`, `paused=false`,
`maintenance_active=false` and `dispatch_held` absent or false confirms
normal dispatch. Use the same helper and repository for all checks.

| Command | Effect |
| --- | --- |
| `xq status --history-limit 20` | Show every active and queued job plus 20 completed jobs. Use zero for live jobs only. |
| `xq cancel job-12 --if-queued` | Remove a waiting job. If it has started, leave it running. |
| `xq cancel job-12` | Cancel a queued job or request that an active job stop. |
| `xq pause` | Let running jobs finish and stop dispatching new ones. |
| `xq pause --abort --if-active job-12` | Pause and stop this job in one operation if it is still active and cancellable. |
| `xq resume` | Resume dispatch. Resuming an empty, healthy queue leaves startup to the next submission. |
| `xq resume --fresh-worker` | Hand a paused, idle queue to the updated executable. Keep existing job numbers, order, commits and deadlines. |
| `xq doctor` | Inspect builder health and recovery diagnostics. |
| `xq doctor --bazel JOB --json` | Inspect an eligible job's process block, including wrapper failures, without contacting Bazel or releasing the builder. |
| `xq recheck job-12 --if-block TOKEN` | Ask XQ to verify one completed job that left processes behind. Use the command from `xq status job-12`. |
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

For queued commands XQ sets `SWIFTBUILD_LAUNCH_IN_PROCESS=YES` and
`XCBUILD_LAUNCH_IN_PROCESS=YES`. [Swift Build](https://github.com/swiftlang/swift-build/blob/a7e946cbf4ce7f11b21f748d20402eb81e61f962/Sources/SwiftBuild/SWBBuildServiceConnection.swift#L587-L604)
uses these settings to run the build service inside its client. This ties
the service lifetime to the client even when a script starts the build.
A wrapper can clear the environment and a toolchain can choose its own
connection mode. XQ still checks for detached processes in either case.

Inside queued commands XQ sets `IBToolNeverDeque=1` to ask `ibtool` and
`actool` to work without a shared `ibtoold` pool. This [tool-specific
setting](https://webdevolutions.blob.core.windows.net/blog/pdf/insider-series-chasing-down-the-most-annoying-build-system-issue.pdf#page=2)
can add startup time for XIBs, storyboards and asset catalogs. It leaves
your shell and Xcode preferences untouched. If a toolchain ignores it,
XQ still checks for surviving processes. See the [Xcode regression and timings](docs/validation/target-mac.md#xcode-file-lists-and-interface-builder).

### Resume after updating xq

Replacing `xq` on disk leaves the existing worker running its previous code.
A paused queue can still have a worker enforcing wait deadlines. If you
manage dispatch, run the following from the affected repository with the
updated executable. Check who paused the queue before resuming it.

```sh
xq --version
xq status --history-limit 5
xq pause
xq status --history-limit 0
```

Let active jobs finish. Once the queue is paused and **Ready to edit** is
true, run the following from a Terminal with the intended build tools.

```sh
xq resume --fresh-worker
xq status --history-limit 5
```

XQ requests ownership between jobs. For waiting work it checks that the
new worker is ready before clearing pause. A busy checkout, active lease,
block or maintenance operation prevents the handoff. No process needs to
be stopped manually. An empty queue leaves startup to the next submission.

After resuming, look for **Job dispatch: enabled**. A queued or running job
keeps its original reference. Use `xq wait JOB` to follow it. If the job
already timed out in the queue, check that no replacement is waiting or
active before submitting again. Use a new request ID for a new attempt.

### Snapshot checks and upgrades

The queue pins a synthetic child of the submitting `HEAD` with XcodeQueue
as its author and reports the snapshot commit. Keep the same `HEAD`,
source bytes and command when retrying with the same request ID. Capture
requires a stable set of bytes, paths and Git refs.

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

### Share a queue diagnostic report

Open the affected project and choose **More (•••) → Diagnostic Report…**.
If the queue won't load, use **Help → Diagnostic Report…** from the main
window. Review the JSON, click **Copy Report** and paste it into your
support conversation. Nothing is sent automatically.

The report compares the last window update with a fresh queue read. It
includes app and CLI versions, installation status, builder health and the
selected job's result when available. The bundled CLI identifies which job
holds each blocked builder, even if a different job is selected. For eligible
process blocks the app also collects local observations without contacting
Bazel, running `recheck` or changing the queue.

The preview omits project paths, branch names, commits, job titles,
commands, logs, tokens and raw error messages. Keep the full output of
`xq status`, `xq doctor` and individual **Copy Details** messages local.

### A job finished but the builder stayed blocked

The exit code describes the command. XQ also checks whether anything is
still using the checkout. Use the updated `xq` for both status and
verification.

**A failed job stays failed after the builder is restored.** Its original
diagnostic stays in history too. Even after a refused recheck, check
[current dispatch](#queue-controls) before deciding that work is blocked.
Another client may already have cleared the block. When it is gone,
skip recovery and address the original failure before repeating the test.

1. Run `xq doctor` from the affected repository. Use the job reference it
   reports, such as `job-12`. Process IDs are separate.
2. Run `xq status job-12` and check its source, commit and command.
3. If it offers `xq recheck`, run the printed command once. XQ checks the
   exact block, processes and checkout before restoring that slot. It keeps
   a manual pause in place. Waiting jobs can start on an unpaused queue.
4. Check `xq status --history-limit 0` and the status of any waiting job.
   A job that hit its queue deadline stays `timed_out`. A timeout on
   `xq wait` alone stops only that client from waiting.

`xq doctor --json` includes `queued_count` and identifies each slot with
a retained job under `blocking_jobs`, even when that job succeeded. Each
entry includes the public reference and whether a targeted recheck is
available. A block without a retained job has no entry. Keep this ordinary
doctor output local because it also contains paths and diagnostic text.

#### Xcode helpers after a build

After a normal command exit, XQ can wait up to 10 seconds for detached
helpers such as `ibtoold` to finish. macOS reports when each process exits,
even for Apple tools that hide their environment. The worker checks for new
processes before restoring the checkout. With no helpers this adds no wait.
An unresolved process or an expired wait keeps the builder blocked.
This works with or without Bazel and preserves the command's exit code.

An older worker can report `escaped_processes` when `ibtoold` outlives
`xcodebuild`. Let the helpers exit naturally. For a helper-only failure,
the recheck requires a matching launch record, no remaining activity and
no daemon tool evidence. A refusal leaves the block in place. A successful
recheck restores the checkout and keeps the original build error, exit
code and logs. Inspect `xq logs JOB` and fix the build inputs before
submitting another job. Cancellation and timeouts cannot use this path.

#### When Xcode runs Bazel

**Keep using your project's build command.** Direct `xcodebuild`, a shell
script and a CI wrapper all use the same check. A build phase can finish
its Bazel work and leave the server warm before a Swift compile fails.
XQ keeps the failure and separately verifies whether the builder is free.
For Xcode exit 65, look in `xq logs JOB --tail 2000` for the first error
or failing test.

For failed commands, XQ checks the original launch and recorded Bazel
client before asking each live server for proof under its command lock.
It never interprets the wrapper's script or log as proof of completion.
If the JVM has already exited, only a job-specific recheck can verify
[the original output base](#after-a-live-server-exits).

**Already blocked on an older version?** Update the CLI or the
[agent integration](#install-agent-integrations) that submits your jobs. Keep the
same queue and cache. Use that updated binary for `status JOB --json` and
`doctor --bazel JOB --json`. A wrapper such as `/bin/zsh -c` used to
prevent inspection even when the job had a valid recheck token. You can
inspect that same block now. Confirm the job, source, commit, command and
token before any recheck. A busy server or missing evidence keeps the
checkout blocked. Never resubmit the build to diagnose a block.

#### Persistent Bazel servers

For a completed Bazel, Bazelisk or Steve command, XQ asks each
identified Bazel server in the builder for its PID under Bazel's own
command lock. This works with `--noidle_server_tasks` and keeps the JVM
warm. A busy server gets one more check after 250 ms, with the slot held.
The check can update Bazel's own command log. Use `xq logs JOB` for the
original command's output.

Even if a client finishes between process samples, XQ can identify its
use of the builder from the verified server and Bazel's own client record
for that launch. This works when a warm JVM still carries an earlier
job's marker. A client record tells XQ which check to run. The server
must still pass the command-lock check.

When both the server and [Xcode helpers](#xcode-helpers-after-a-build)
remain, XQ identifies the original servers before waiting and verifies
the same servers again before asking for the command lock. If a failed
build needs server verification, XQ captures the output base before
waiting. That lets a later recheck find a custom cache even if the JVM
exited during the wait.

Older versions could report `tool_activity_unverified` after a successful
test if XQ stopped a helper that outlived the test command. The updated
`xq` can verify the existing block without repeating the test. Leave the
builder and Bazel cache alone.
Starting a new server or running `bazel shutdown` can replace the evidence
XQ needs.

If the original Bazel server exited on its own, the job-specific recheck
can verify the records it left in the output base. XQ searches standard
Bazel caches and nested Xcode build directories even when there are no
`bazel-bin` links or output paths in the log. See
[how to check the original records](#after-a-live-server-exits).

If verification fails, leave the checkout untouched. **Check the last
line of the `recheck` error.** When Bazel verification refuses, XQ tries
to include a redacted JSON report for that same block. It makes no
additional request to Bazel. Share only the JSON line.

If there is no report, collect one promptly from any worktree of the
same repository. You can do this for an existing block without repeating
`recheck`.

```sh
xq doctor --bazel job-12 --json
```

This read-only command works for a completed job that still has an
eligible process block. Check the timing of each field.

- `at_exit` records why the worker blocked the builder.
- `at_recheck` records why the later probe refused. Only the JSON line
  from that attempt includes this field.
- `observation` and `candidates` describe the subsequent read. A helper
  can exit between checks, leaving only a matching JVM. A matching
  record alone never authorizes checkout restoration.

**If the client file changed after the job**, look at `output_base` and
`worker_record` together. Bazel reuses its `lock` file for later commands.
The offset in `client_record_offset_ms` measures when the file changed
relative to exit (`after_exit`) or launch (`before_launch`). It cannot
identify who changed it. XQ never releases a builder based on elapsed time.

- `retired_records_match` with `after_exit` means XQ found independent
  evidence from the original worker. Follow the
  [job-specific checks](#after-a-live-server-exits) below.
- `later_or_stale_client`, `worker_record_unconfirmed` or
  `retired_server_changed` means XQ could not confirm the original server
  and its retirement. Leave the builder and cache untouched and share the
  report. A directory hint cannot replace a missing worker record.

If `marked_non_java` appears alongside a `matched` JVM, check the
`job_marker` candidate. For example, `SWBBuildService` means a Swift
Build service survived. A matching JVM record alone cannot clear the
builder. An optional `exit_log_match: true` means a marked process that
started during the job matches the PID and category in the exit log.
This is a diagnostic hint only.

An updated CLI can identify these services in older logs. The launch
settings apply only to new jobs started by an updated worker. For an
existing block, leave the checkout alone and let the service exit.
After a refused recheck, an operator can use the read-only report above
to confirm that the extra process has disappeared before trying the same
block again. The [agent retry limits](#install-agent-integrations) still apply.

Both reports omit paths, arguments, log text, PIDs and control tokens.
For older versions, include any short code such as `[bazel:command_exit]`
alongside the JSON. Keep the full error, ordinary `doctor` and `status`
output local. See the
[report guide](docs/validation/target-mac.md#diagnosing-a-blocked-job-without-contacting-bazel)
and [Bazel checks and their limits](docs/validation/target-mac.md#persistent-bazel-servers).

If `observation` says `live_records_match` after a refused recheck, you can
test the running server separately. This can update Bazel's own command log.

```sh
xq doctor --bazel job-12 --probe-idle --json
```

`idle_probe: "idle_confirmed"` means the same servers answered the
nonblocking check at that moment. The checkout stays blocked. This
diagnostic cannot start a server, restore files or dispatch a job.

#### After a live server exits

Use the updated CLI in the same repository. Choose the **completed job
holding the builder**, even if another job is waiting. The account helper
is `~/.local/share/xcodequeue/agents/xq`. Your shell may have a different
version on `PATH`.

```sh
JOB=job-12
xq doctor --bazel "$JOB" --json
xq status "$JOB" --json
```

Start without a path. XQ looks for the original workspace and client
records. It can do this for a job run by an older worker. If a wrapper
uses a custom cache, choose one of the following options for `doctor`.
Do not run `bazel info` to find the path. It can start a new server.

| What you know | Option to add |
| --- | --- |
| The wrapper's own cache directory | `--bazel-search-root "$CACHE"` |
| The original output base itself | `--bazel-output-base "$BASE"` |

Use absolute paths from the wrapper configuration or a generated Xcode
project's `BAZEL_OUTPUT_BASE` setting. A missing explicit path gives
`hint_unavailable` or `search_root_unavailable`. Omit that option to try
automatic discovery.

When `client_record_issue=after_exit`, the worker must have saved a private
record for this job. New workers record the exact JVM and server files
(`worker_record=server_identity`). Older workers can identify the original
output directory and lock file (`base_identity`). XQ checks the older
record against the job's completion, the unchanged JVM launch record and
the latest client's exit. Missing or incomplete evidence keeps the block.
Updating XQ does not require migrating the queue or repeating the build.

For a `tool_activity_unverified` job or a failed command with recorded Bazel
activity, look for **both** `observation=no_live_candidates` and
`output_base=retired_records_match`. Require `launch_matches=true` and
`bazel_client_recorded=true`. Confirm the source, commit, command, outcome,
exit code and unchanged `job.recheck_token` locally. Set `TOKEN` to that
token. Add the same location option to `recheck` only if you used one
for the matching report.

```sh
xq recheck "$JOB" --if-block "$TOKEN"
xq status --history-limit 0
```

Use this once, either as the initial check or when new records resolve a
previous live-server or missing-location refusal. XQ repeats the checks
under lock. A refusal keeps the block in place. A successful recheck
preserves the original test result and can start waiting jobs if the
queue is unpaused. Check those jobs before submitting more work.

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
The [native Xcode and Bazel fixture](docs/validation/target-mac.md#native-xcode-and-bazel-builds)
introduces a Swift compiler error, fixes it and checks that the next build
can reuse the same server without manual recovery.

The [GUI guide](gui/README.md) covers native window tests and
[regenerating these screenshots](gui/README.md#refresh-the-readme-screenshots)
with the Atlas sample queue.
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
