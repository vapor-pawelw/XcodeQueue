# Failure modes and edge-case requirements

This is the review checklist for design and tests. A queue is not safe merely because it
normally runs one command at a time.

## Queue ownership, fairness, and deadlock

- One logical owner controls queue admission and the builder lease. GUI, CLI, hooks, and
  agents are clients; none may maintain an independent queue.
- FIFO order is based on durable accepted sequence numbers, not filesystem mtime or
  process scheduling. Cancellation/removal must not reorder unrelated jobs.
- A waiting client timing out must remove only its own waiting request. It must not
  release an active job's lease.
- Queue-wait timeout and build execution timeout are separate. A long wait must not
  consume the build's runtime allowance.
- Persist a pause before another job can be claimed, including when the active
  job finishes as the pause arrives. An abort targets only the active job at the
  moment of the pause. Keep later jobs in order.
- Queue locks are never held while downloading LFS assets, building, or waiting for user
  input. The exclusive *lease* may cover builder mutation/build, but state-store locks
  should be short transactions.
- Avoid nested admission: a queued wrapper that invokes another queue-aware build tool
  must inherit one lease or fail with an actionable message, never wait on itself.
- Define behavior for user builds and CI-like jobs submitted alongside agent requests.
  Priority classes must not starve ordinary jobs.
- Multiple repositories on one machine need either a machine-wide resource policy or a
  clearly scoped queue. A repo-only queue cannot protect shared CPU/RAM/destinations from
  another checkout.

## Crashes, cancellation, and recovery

- Agent exits while job waits: cancel on request or keep it only if explicitly detached;
  do not infer intent from a vanished terminal alone.
- Queue client dies while the build child lives: retain the lease until the process tree
  is confirmed stopped or safely transferred to a supervisor.
- Process crashes/reboots during source staging: startup recovery must determine whether
  the builder is at baseline, a partial checkout, or an active build. Unknown state means
  fail closed and require a safe recovery action.
- PID reuse: owner identity must include process start time or an OS-held lock, not PID
  alone.
- SIGINT, SIGTERM, timeout, GUI cancel, and force quit should stop the process group,
  wait for termination, record the outcome, and restore the builder before releasing it.
- SIGKILL/power loss cannot run cleanup handlers. Recovery must be journaled and
  idempotent; do not assume `finally`/trap handlers always run.
- Preserve partial logs and failure evidence. A failed cleanup/restoration is not a
  normal build failure; mark the builder unhealthy and reject later jobs until repaired.
- During abort-and-pause, distinguish paused and stopping, paused and restoring, and
  paused and ready. If user edits or other processes make restoration unsafe, preserve
  the changes and report a blocked builder.
- Queue state corruption or unsupported schema version must not silently reset state or
  discard running-job evidence.

## Source snapshot correctness

For the first version, verify that each job uses its pinned commit, including when
the submitting branch moves or its worktree has local changes. If the builder is
the main worktree, cover staged and unstaged edits, untracked-file collisions,
pause/resume, and changes that prevent restoring the original checkout.

Check these cases for opt-in snapshots.

- Cover clean, staged-only, unstaged-only, mixed, rename, deletion, file mode, symlink,
  and untracked-file changes.
- Define ignored files explicitly. Do not copy all ignored files: they can include
  secrets, caches, local credentials, and large irrelevant assets.
- If a source file changes after job submission, the current job must remain bound to
  the captured content and report that later edits were not included.
- Retain unchanged, unpopulated submodule gitlinks. Refuse snapshots of populated
  submodules or changed gitlinks until the builder can stage those contents.
- Generated files, project generation, resource scripts, and repository tooling may
  consult branch name, commit SHA, or Git status. Preserve or explicitly emulate that
  metadata in the builder.
- Preserve line endings, executable bits, symlinks, case behavior, and Unicode paths.
- Detect source changes that happen during capture or verify capture by manifest/hash.
- A job must not cause another queued job to inherit uncommitted files or generated
  inputs from the prior build.
- Preserve the submitting worktree's index, branch and working files. The
  snapshot uses the usual queue-owned pin until the job is finalized.

## Git LFS and other assets

- LFS pointer present, payload absent: report the exact missing file and whether the
  configured fetch source is reachable; do not feed pointer text to a build silently.
- LFS object present in shared object storage but not materialized in builder: verify
  that checkout/sync uses the shared object locally and materializes the content.
- Refuse snapshots of new or changed LFS content. Unchanged payloads must match
  the committed pointer, which the builder uses for its existing preflight.
- Git LFS smudge/fetch failure or partial transfer: retain an actionable failed state;
  a retry must be idempotent and must not corrupt builder files.
- Vendor directories and generated frameworks may be LFS-managed or read-only. Validate
  permissions, copy behavior, and expected scripts against actual build targets.
- Do not prune shared `.git/lfs/objects` or automatically delete a build workspace's
  materialized assets.
- Separate asset acquisition from build resource leasing if possible; show
  `waiting-for-assets` distinctly, with its own cancellation/timeout.
- Consider disk headroom before materializing missing objects or producing DerivedData.

## Build tools and shared machine resources

- A single top-level slot does not serialize processes started outside the queue, such
  as Xcode GUI builds, IDE indexing, previews, background scripts, or another repo's
  queue. Document scope and show a warning where detectable.
- Keep one build/test job at a time initially, but preserve internal Bazel/Xcode action
  parallelism. Do not confuse queue concurrency with `--jobs` or Xcode's target
  parallelism.
- Bazel/Xcode may start detached servers or child processes. The queue must not mark a
  job complete while work that mutates shared resources is still running.
- Simulator/device operations can contend even when builds are serialized. Reserve a
  destination or refuse conflicting test runs; never erase or shut down an unknown
  user's simulator without confirmation.
- Different Xcode versions, SDKs, schemes, test plans, signing, and environment variables
  can invalidate warm state. Record relevant inputs and avoid leaking secrets.
- Build scripts may write into `Vendor`, source files, generated project files, or
  shared `/tmp` paths. Identify outputs and ensure next jobs start from their requested
  source snapshot.
- If a tool is missing or a project isn't focused/included in the workspace, provide a
  preflight diagnostic rather than entering the queue and failing late.
- Large stdout/stderr can exhaust memory/disk. Stream to bounded/rotated files and keep
  useful tails; do not truncate the underlying exit status.

## Disk and cleanup

- Disk full during snapshot, LFS checkout, DerivedData, Bazel output, logs, or result
  collection must leave the queue recoverable and name the affected path/category.
- Reserve headroom before accepting expensive work; treat estimate as advisory and
  update observed usage.
- Never run `bazel clean --expunge`, delete output bases, remove LFS objects, or prune
  worktrees as routine recovery.
- Cleanup is a separate preview/apply operation. Preview exact paths, sizes, owners,
  job references, and whether content is recoverable. Require explicit confirmation for
  destructive changes.
- Dedicated builder cleanup holds the builder lease while the queue is paused and the
  builder is idle. Validate ownership and resolved paths before removing generated
  outputs. A symlink in the builder may point at a shared cache.
- Retain enough job metadata/logs to diagnose failures without keeping unbounded build
  output forever. Retention may delete only XcodeQueue-owned artifacts, never user
  worktrees or shared caches.
- APFS clone optimization is opportunistic. Detect filesystem support; use a correct
  fallback; never make correctness depend on clones being zero-cost.

## GUI/API security and usability

- Bind any local web UI/API to loopback by default; no unauthenticated network listener.
- Do not expose arbitrary shell execution through the GUI. Use allowlisted build/test
  presets and validate paths remain within the repository/worktree roots.
- Escape log output and treat filenames, branch names, and process output as untrusted
  display data.
- Prevent accidental duplicate enqueue on UI retries; show queued/running state and the
  source identity before confirmation.
- Cancellation is not deletion: retain the job record, logs, and failure state.
- Accessibility, keyboard operation, and an understandable waiting state matter if the
  GUI is used while a build takes a long time.

