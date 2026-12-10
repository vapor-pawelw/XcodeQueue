# Implementation plan

This plan starts with committed-source handoff and LFS verification before adding the
queue and GUI.

## Phase 0 — repository-specific discovery

- Identify one representative module build, one test target, and an app/vendor target
  that exercises relevant LFS assets.
- Inventory LFS paths, local-only/ignored inputs, project-generation steps, Xcode
  schemes, Steve behavior, Bazel invocation behavior, simulator needs, and build outputs.
- Identify a fixed path for the default dedicated builder. Support explicit registration
  of the repository's main worktree as an alternative.
- Confirm how the repository's Bazel 9 output base is derived for the fixed workspace
  path and inspect shared temp/reporting files used by Steve/Xcode build phases.
- Audit candidate source code and dependencies if considering reusing `lock`, `xcslot`,
  or `xbq`; no installation or repository mutation is part of this phase.

**Exit:** written inventory, an approved builder path, and a list of representative
build/test commands with asset requirements.

## Phase 1 — commit handoff and LFS

- Queue a local commit SHA from a task worktree and build that commit from the fixed
  builder, including after the task branch moves.
- Report the selected SHA and explain when staged, unstaged, or untracked changes are
  excluded.
- Prove LFS pointers resolve to materialized content in the builder using the shared
  LFS object store. Test both already-cached and missing-payload cases.
- Verify checkout and restoration in both builder modes, including when the main
  worktree has user changes or a run is interrupted.

**Exit:** source identity is reproducible and the build sees correct LFS content, or the
design is rejected before any queue is implemented.

## Phase 2 — serial CLI runner

- Create a dedicated stable build worktree by default, or register the main worktree
  when the user selects it. Record the builder's health and checkout before staging.
- Implement one-slot FIFO admission, durable job IDs/state, bounded logs, status, cancel,
  pause/resume, abort-and-pause, wait timeout, run timeout, and crash recovery.
- Run one representative `xcodebuild` verification through the repo-supported path;
  preserve the repo's existing Bazel 9 settings and stable builder path.
- Validate output collection and ensure build-created changes do not leak into the next
  job or user worktree.
- Verify that pausing blocks dispatch even at job handoff, and that abort-and-pause
  retains logs and restores the checkout or reports that it is blocked.
- Provide a read-only `doctor`/preflight before accepting the first job.

**Exit:** exact source SHA/content identity reported; success, failure, cancellation, and
forced-interruption tests all leave the builder either healthy or explicitly blocked.

## Phase 3 — agent workflow and guardrails

- Update the private workflow instructions first, then propose exact repo root
  `AGENTS.md` language once behavior and command names are settled.
- Add supported agent hooks for detected direct build/test commands, with warning mode
  first and a documented bypass for deliberate human diagnostics.
- Test classification for Bazel, xcodebuild, Steve, scripts, shell wrappers, pipelines,
  and harmless commands; avoid blocking CI or routine `--help`/query commands.
- Confirm shell-tool timeout guidance includes queue wait time; permit job submission
  that returns an ID for long waits.

**Exit:** agent instructions and hooks cover known paths, false positives are measured,
and bypass limitations are explicit.

## Phase 4 — queue UI

- First assess whether a candidate queue UI can safely display/control the selected
  coordinator state without becoming a second scheduler.
- If not, build a small local-only dashboard on the stable queue API/state model.
- Include queued/running/recent jobs, worktree/branch/source identity, wait duration,
  asset preflight, logs, outcome, cancellation, and builder health.
- Bind to loopback, avoid arbitrary shell input, and require confirmation for destructive
  actions.

**Exit:** UI can be stopped/restarted without affecting queue correctness; CLI remains
fully usable.

## Phase 5 — operational hardening

- Test reboot, sleep/wake, PID reuse simulation, process-tree escape, disk-full
  conditions, corrupt queue state, duplicate submissions, and interrupted restoration.
- Add explicit cleanup preview/apply for generated artifacts and output directories
  owned by the dedicated builder. Require the builder to be paused and idle, and
  expose the same operation through the CLI and GUI.
- Measure queue wait, build runtime, LFS materialization, cache hits, disk use, and
  builder health on real jobs. Adjust concurrency only if evidence supports it.

## MVP acceptance criteria

1. Agents can edit in independent worktrees while the builder remains reserved.
2. Two simultaneous submissions are ordered; at most one mutates the builder or runs a
   local verification job at a time.
3. Every job records the commit SHA it builds. The dedicated builder is the default.
   An explicitly selected main worktree can run jobs and safely restore its checkout
   without overwriting user changes.
4. Required LFS files are materialized correctly in the builder; missing assets fail
   visibly and are never mistaken for valid content.
5. A failed, cancelled, timed-out, or interrupted job cannot leave the next job building
   mixed source. An uncertain builder state is blocked, not silently repaired.
6. Queue state and logs survive the agent client exiting; stale ownership is recovered
   without relying on PID alone.
7. Build artifacts/caches remain outside task worktrees and existing cache configuration
   is not silently changed.
8. Users can inspect and cancel jobs from CLI; GUI is optional for MVP.
9. The runner only switches the configured builder. Existing task worktrees and
   branches are preserved, and Bazel/LFS cleanup remains a separate operation.

