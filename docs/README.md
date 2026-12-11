# XcodeQueue planning

This directory holds the design and implementation plan for a local build queue for
`buyers-app-ios`. The intended workflow is parallel code editing in Git worktrees and
serialized, reproducible local builds from a stable build workspace with shared Git LFS
objects and warm build state.

This is planning, not an implementation contract yet. Decisions marked **Open** need a
prototype or an explicit choice before implementation.

## Documents

- [Architecture and workflow](architecture.md)
- [Research and prior art](research.md)
- [Risks and edge cases](edge-cases.md)
- [Milestones and acceptance criteria](plan.md)
- [Implementation work items](work-items/README.md)
- [Orchestrator brief and dependency graph](work-items/orchestrator.md)

## Current repository observations

Observed in the `buyers-app-ios` checkout on 2026-12-10:

- The current checkout is on `feature/OCTO-456-live-vin-scanning`; a second linked
  worktree exists at `~/Developer/buyers-app-ios-octo-455`.
- The shared Git LFS object store is approximately 3.1 GB. `git lfs ls-files` reports
  20,826 entries; that count does not imply every LFS file is needed by every build.
- The repository's default build/test workflow is `xcodebuild`; Bazel is used by the
  repository's Xcode build integration and can also be invoked directly when requested.
- The default Bazel 9 configuration already defines a local disk cache, a repository
  cache, a remote cache, and a common `--output_user_root`. Bazel still has a
  workspace-specific output base; the stable build-workspace path should keep its local
  build state stable. Do not replace these settings with generic cache recommendations
  without measuring and reviewing the repository's Bazel guidance.
- Repository guidance says not to create extra worktrees by default in this large,
  LFS-heavy checkout. This project is an explicit design exercise for a dedicated
  workflow, not authorization to repurpose or remove existing worktrees.

## Working assumptions

1. Agents and humans normally edit in task worktrees. When the main worktree also
   serves as the builder, pause the queue before editing it.
2. The first useful version runs one top-level local verification job at a time. Bazel
   and Xcode retain their own internal parallelism within that job.
3. Each build request pins a commit from the submitting worktree. Local commits work
   without a push. Use `xq run --snapshot` to capture worktree edits on demand.
4. Required Git LFS assets are materialized in the stable build workspace, while all
   worktrees continue to share the Git LFS object store.
5. Queue instructions in `AGENTS.md` are useful but advisory. Where the agent harness
   supports pre-command hooks, those should redirect or reject unqueued build commands;
   enforcement limits must be documented.
6. No external project is selected as a runtime dependency yet. We will borrow and test
   ideas from the projects in [research.md](research.md).

## Builder selection

The default setup creates and registers a separate worktree under a hidden directory
outside the repository, such as `~/.local/share/xcodequeue/builders/<repo-id>`. An explicit
setup option, provisionally `xq init --use-main-worktree`, registers the repository's
main worktree instead. Either setup gives the queue one builder at a fixed path.

When using the main worktree, `xq pause` lets the active job finish. Use
`xq pause --abort` to request cancellation and restoration immediately. Wait for
the runner to report that the paused builder is ready before editing. `xq resume`
allows the next job to start. The runner checks for local changes before switching
commits. Pause is controlled explicitly by the user.

