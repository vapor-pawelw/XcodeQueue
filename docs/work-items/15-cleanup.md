# XQ-15 · Dedicated builder cleanup

**Input** · [Registration](02-setup-and-source.md), [store](03-durable-state.md).
**Handoff** · [Binary integration](17-binary-integration.md) and [GUI](16-gui.md).

**Own** · `internal/cleanup/` and cleanup fixtures.

Expose `xq clean` preview with paths and estimated bytes. Remove only explicitly
registered, XcodeQueue-owned artifacts and builder-specific output directories
on `--apply`. Require dedicated mode, pause, a healthy idle builder and an exclusive
maintenance lease. Recompute the allowlist and validate resolved paths at apply
time. Keep queue history, the worktree checkout, user files and shared LFS/Bazel
caches outside the scope. Report partial failures and release maintenance ownership
once safe.

**Accept** · Tests cover preview without deletion, explicit apply, active/paused
mode checks, main-worktree refusal, unknown paths, symlink escape and preserved
checkout, logs and shared caches.
