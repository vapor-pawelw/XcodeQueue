# Proposed architecture

## Goal

Allow multiple agents to edit independently without multiplying the expensive build
workspace, LFS materialization, Xcode DerivedData, or Bazel local output state. Route
local verification through a visible queue and make every result traceable to the exact
source state tested.

## Non-goals for the first version

- Running builds concurrently in multiple workspaces.
- Replacing the repository's Xcode, Steve, Bazel, LFS, or cache configuration.
- Building a general-purpose agent orchestrator, Git GUI, or CI system.
- Automatically merging, cherry-picking, committing, deleting worktrees, or cleaning
  build caches.
- Treating `AGENTS.md` as a technical enforcement boundary.

## Workspace roles

```text
repository Git metadata and shared LFS object store
  ├── task worktree A: agent edits, no direct local builds
  ├── task worktree B: agent edits, no direct local builds
  └── dedicated builder slot(s): fixed paths, one job per slot at a time
       ├── required LFS files materialized here
       ├── stable Xcode/DerivedData context
       └── stable Bazel workspace/output-base identity
```

By default, setup creates a separate linked worktree reserved for builds under a
hidden XcodeQueue directory outside the repository. A user can register the main
worktree or enable a second dedicated slot. Each slot has a fixed path and its
own checkout state. Git worktrees share Git objects, and linked worktrees normally
share Git LFS object storage. The runner materializes required LFS files in the builder.

Under the exclusive build lease, the runner records the original checkout and checks
out the requested commit detached. It restores the original checkout before releasing
the lease. In main-worktree mode, it waits if there are staged or unstaged tracked
changes or if switching commits would overwrite an untracked file. If changes appear
during a job and make restoration unsafe, the runner preserves them and blocks the next
job. Users can pause the queue and wait for the builder to be ready before editing
the main worktree.

## Job lifecycle

```text
submitted → accepted → waiting → staging → checking-assets → running
                                      ↘ blocked/error
running → collecting-result → restoring-builder → succeeded/failed/cancelled
```

Each job should record at least:

- Stable job ID, creation time, requesting agent/user, source worktree path, branch,
  and the full SHA of the commit selected at submission.
- Requested operation, target/scheme, destination, configuration, and normalized
  command. Avoid storing secrets or full environment dumps.
- Queue position, enqueue/start/end times, builder identity/path, log/result paths,
  process identity, and terminal outcome/exit code.
- LFS preflight findings and the exact source identity checked before and after the
  build.
- Recovery state sufficient to determine whether the builder is safe to accept a new
  job after a crash.

The job ID remains stable across status checks and cancellation. A client retry after a
lost response should not accidentally enqueue the same request twice; use an
idempotency key scoped to the submitting client/request.

## Source selection

By default, the CLI resolves the submitting worktree's `HEAD` to a full commit SHA
when the job is submitted. The commit can be on a local branch. Later commits, staged
or unstaged changes, and untracked files are excluded from the build. The CLI reports
the selected SHA and tells the caller when their worktree has excluded local changes.
The runner checks out that SHA in the configured builder, including when a branch has
moved since submission.

`xq run --snapshot` builds a Git tree from the indexed paths' current worktree
bytes and any exact nonignored untracked paths named by `--include`. It
builds the tree with a private Git index and rechecks the captured inputs
before admission. The synthetic commit has the submitting `HEAD` as parent
and a stable identity for the same parent and tree, so request-ID replay uses
the same admission contract. Edits can continue after the queue pins the
snapshot. The user index, branch and working files retain their state.
The submitting worktree must be separate from all registered builders. For staging and
restoration the worker uses a private Git common directory to disable
checkout transformations while keeping the builder's HEAD and index.
It verifies the final bytes after LFS materialization and before recording
launch intent. The saved source mode keeps this behavior across worker
restarts and recovery. The worker lease keeps queue workers serialized.
An external writer can still race verification and process launch.

## Queue and locking model

The default build capacity is one. A dedicated pool supports two concurrent
jobs when each caller declares separate outputs and no shared mutable resources
with `--isolated`. The queue remains FIFO by accepted sequence number,
with explicit cancellation and bounded waiting. A per-slot build lease covers the full
stage → asset-check → build/test → result collection → builder restoration transaction.
No second job can mutate the builder while the lease is held.

### Pause and abort

- `xq pause` persists the pause immediately and lets the active job finish normally.
  `xq resume` clears the pause. The queue checks the pause flag in the same state
  transaction that claims the next job.
- `xq pause --abort` persists the pause and requests cancellation of the active job
  in one state transaction. The runner begins cancellation immediately, including
  during preparation. It holds the lease until build activity has stopped and the
  original checkout has been safely restored. Later jobs stay queued in order.
- Keep the cancelled job and its logs in history. If the builder cannot be restored
  safely, show it as blocked. Show that it is ready to edit only when it is paused,
  idle, and safely restored.

The CLI and GUI send these actions to the queue runner. The runner owns process
cancellation and stores the pause state with the rest of the queue state. Agents
submit jobs and read status through the CLI. File activity is shown in status as a
diagnostic signal, while pausing and cancellation require an explicit action.

Both builder modes support normal pause and resume. Present the abort-and-pause
action primarily in main-worktree mode, where the user may need the checkout back.

Use an OS-level lock or a small coordinator with durable state; do not rely on a
lock-directory that can remain stale after a crash. The implementation must distinguish
a live owner from a stale PID (PID reuse is possible), and must not declare a slot free
while a child build process is still alive. A small GUI/dashboard can be a read/control
client for this queue state; it should not own the lock or implement separate scheduling
semantics.

**Open:** decide whether to build on a proven queue primitive (for example `lock`) with
a repository-specific staging wrapper, or implement a small XcodeQueue coordinator.
The queue primitive must support macOS, usable process-group cancellation, reliable
crash recovery, machine-readable state, and an acceptable dependency/security posture.

## Build execution and caches

- Invoke repository-supported entry points and preserve their arguments. The current
  default is `xcodebuild`; use Bazel directly only when requested or required by the
  task's established workflow.
- Ordinary jobs hold exclusive dispatch through restoration.
  Bazel and Xcode can still parallelize work inside the running job.
- Keep each builder at a stable absolute path so Xcode and Bazel can retain useful
  workspace-local state.
- Keep the repository's existing Bazel cache settings unless evidence supports a
  reviewed change. Shared disk/repository/remote caches are distinct from output bases
  and source workspaces.
- Do not routinely expunge or delete Bazel output bases, DerivedData, LFS objects, or
  queue state. Provide inspection and explicitly confirmed maintenance separately.
- Do not pass arbitrary caller environment into the builder. Define a small allowlist
  for build-relevant variables, redact secrets from logs, and record non-secret
  configuration affecting reproducibility.
- Simulator/device work should have an explicit resource policy. The initial single-job
  lane avoids build/test collisions; any later parallel lane must lease destinations
  separately and must not imply all simulator work is isolated.

## Asset policy

1. Inventory which LFS paths and other local files representative module/app builds
   actually consume; don't assume all 20,826 LFS entries are needed for every job.
2. Materialize required LFS content in the fixed builder. Keep LFS downloads and
   materialization explicit and visible in job status.
3. By default, do not fetch missing assets while holding the build lease if that would
   make queue latency unpredictable. Either preflight/fetch before the build slot is
   reserved, or expose a distinct `waiting-for-assets` job state and cancellation path.
4. Never delete shared LFS objects as queue cleanup. LFS pruning is a separate,
   deliberate maintenance operation.
5. Verify that snapshot/mirror handling does not replace local LFS content with pointer
   text at build time, and that builds using Vendor LFS content behave correctly.

## User and agent interface

Initial interface should be CLI-first:

- `xq build ...` / `xq test ...`: submit or wait for a job from an edit worktree.
- `xq status [JOB]`: inspect queue, active job, source identity, and recent outcomes.
- `xq logs JOB`: read bounded output/logs.
- `xq cancel JOB`: cancel waiting work or signal a running process group and wait for
  confirmed termination.
- `xq pause` / `xq resume`: hold subsequent jobs while the current job finishes, then
  resume dispatch when the user is done editing the builder.
- `xq pause --abort`: pause dispatch and cancel the current job so the builder can
  be returned for editing as soon as cancellation and restoration finish.
- `xq doctor`: check builder registration, Git/LFS readiness, lock/coordinator health,
  toolchain, disk headroom, and configuration.

The names are provisional. Avoid a free-form remote command API in the dashboard.
Build/test operations should be named presets or allowlisted invocations; the source
worktree is an input, not a command execution authority. A later GUI can show queue
position, source branch and SHA, asset checks, progress/log tail, cancellation,
and result relevance.

### Dedicated builder cleanup

The GUI can offer a cleanup action for a dedicated builder, backed by the same CLI.
Preview the paths and estimated space to recover. Apply only on explicit request,
while the queue is paused and the builder is idle. The cleanup shares the builder
lease and is limited to XcodeQueue-owned generated artifacts and builder-specific
output directories. Keep the worktree checkout, queue metadata and logs, and shared
Git LFS and Bazel caches out of the cleanup scope.

## Enforcement layers

1. Root `AGENTS.md`: states worktree-only editing and queued local builds; links to the
   workflow doc and gives supported commands.
2. Queue CLI: validates that the source is a worktree of the configured repository.
   The runner starts jobs only when the builder is idle, healthy, and safe to switch.
3. Agent pre-command hooks where supported: detect direct Bazel, xcodebuild, Steve,
   test, and repository build-script invocations; explain the queue command instead.
4. Optional PATH shims only if hooks miss relevant commands. Test for recursive wrapping,
   `env`/`cd`/pipelines, shell quoting, and developer commands like `--help`/`-version`.
5. CI/review checks can verify documentation/config changes, but cannot guarantee a
   local agent used the queue for every command.

This is cooperative enforcement, not a security boundary. Manual Xcode GUI builds,
processes started by IDEs, scripts that evade classification, and users who opt out can
still run outside the queue. Document this rather than promising universal prevention.

