# XQ-28 · Optional persistent dedicated builder pool

Let independent builds overlap on the same Mac. Use one durable queue and
stable public job references per repository, with the current one-builder
behavior as the default. See [runner](09-runner.md) and [state contract](contract.md).

## Deliverable

- Implement an opt-in pool with at least two persistent dedicated worktrees.
  Keep the main worktree an explicit single-builder mode. Decide and document
  an upgrade path that preserves existing queue history and pending jobs.
- Make job claims exclusive to a builder and job. Persist builder-specific
  lease, journal, health and restoration state; after restart, prove a slot is
  safe before reuse. An isolated failed slot should leave another healthy slot
  usable. Resolve cross-slot resource uncertainty conservatively.
- Make it explicit which jobs may overlap. Preserve exclusive scheduling for
  commands that may share external outputs, simulators or devices. Provide a
  stable way for parallel builds to select per-slot outputs such as Xcode
  DerivedData or Bazel output_base. Document a working example without guessing
  the resource needs of arbitrary shell commands.
- Pause must stop new dispatch globally. Cancellation and guarded abort must
  respect the requested job and preserve successor jobs. Keep recovery and
  maintenance safe across all active slots. Represent multiple active jobs
  honestly in CLI status and the GUI, or provide a deliberately bounded
  backwards-compatible path that makes current support explicit.
- Own scheduling and durable-state changes, pool setup and targeted CLI/UI
  presentation. Keep overlap with snapshot admission and LFS instrumentation
  narrow. Report any required protocol changes and a plan for combining branches.

## Acceptance

Show actual command overlap with two slots and serial execution in the default
mode or for exclusive jobs. Cover independent failures, crash and restart,
cancellation, global pause/resume, upgrade from existing state, maintenance and
resource isolation. Use isolated repositories and compare one versus two slots
with the same workload. Leave real project timing to the target Mac.

## Implementation contract

- `xq init --builder-pool` adds a second dedicated worktree. Setup acquires
  the worker lock before changing the queue format. If a worker still owns the
  lock, setup refuses and preserves the single-builder queue. Promotion holds
  maintenance until both worktrees are verified and bound.
- The worker owns the repository lock for its whole lifetime. Each slot
  keeps its own claim, restoration journal and block in the same versioned
  state file. Pool state binds each slot to its individual Git metadata
  directory, worktree directory and checkout lock. Moving another linked
  worktree to the slot path does not authorize staging, restoration or cleanup.
  A restarted worker must reconcile both journals before it dispatches.
- Git inherits the slot checkout lock before staging, restoration and slot
  creation. If Git survives the worker or setup process, its inherited lock
  keeps the mutation unverified. Setup persists that lock identity in state
  v2 before creating the second slot, so a legacy binary refuses access during
  interrupted setup. Once Git is quiescent, recovery can release the setup
  lease and return to the single-builder queue. An incomplete slot that was
  never bound requires manual inspection before retrying pool setup.
- A failed preflight that cannot verify a slot requeues the job at its original
  position and quarantines the slot. Unverified Git or build activity holds the
  whole pool. Once recovery proves an isolated slot's Git and job are quiescent,
  a remaining checkout failure is local to that slot. Blocks left by exclusive
  jobs hold the pool until recovery succeeds. Pause and let unrelated active
  jobs finish if you need to recover a busy pool. Waiting deadlines continue
  to expire while paused or blocked.
- `--isolated` is part of request identity and requires pool mode. It is
  a declaration by a trusted caller. Jobs must avoid shared write paths,
  detached build services without verified quiescence, simulators and
  physical devices, including indirect use through wrappers and scripts.
  Set any tool-specific caches and output paths explicitly. Bazel daemon
  supervision still uses the existing quiescence checks.
- Queue and doctor JSON use schema v2 for pools. The summary builder mode
  is `dedicated_pool`. The `builders` array gives each slot's path, output
  directory, health, verification state and active job when present.
  `active_job_ids` lists public job references in slot order when nonempty.
  `dispatch_held` is true on a pool-wide recovery block. Schema v1 remains
  the format for single-builder queues and individual job reports.

## Target Mac benchmark

Use the same committed macOS target and Xcode selection for both runs. Build
an isolation-safe scheme with the command in the [README](../../README.md#run-parallel-builds).
For a fair cold-cache comparison, put DerivedData and package checkouts
under separate per-job directories in both modes. In the pool, use
`$XQ_SLOT_OUTPUT_DIR/$XQ_JOB_ID`. For the single builder, give the wrapper a
temporary output base on the same volume and append `$XQ_JOB_ID`.

1. Register a disposable checkout with `xq init`. Pause it, submit two builds
   without `--isolated`, and time `xq resume` followed by waiting for both
   references. Save both `xq status JOB --json` results.
2. Pause the idle queue and run `xq init --builder-pool`. While paused,
   submit two builds of the same commit using `--isolated` and fresh
   per-job outputs. Time resume through both completions and save the job
   results again.
3. Compare total wall time and each job's `started_at`, `exited_at` and
   outcome. Confirm that the two command intervals overlap only in the pool
   run. Repeat with equivalent cache conditions if staging or package
   resolution dominates the result.

The automated fixture comparison runs the same two held-duration commands
through the composed CLI in separate temporary repositories.

```sh
go test ./tests/e2e -run '^TestBuilderPool' -v
```
