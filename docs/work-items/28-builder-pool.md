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
