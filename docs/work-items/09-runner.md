# XQ-09 · Background runner and builder lease

**Input** · [Registration](02-setup-and-source.md), [store](03-durable-state.md),
[process](04-process-and-logs.md), [checkout](05-checkout-and-restore.md),
[LFS](06-lfs-assets.md).
**Handoff** · [Binary integration](17-binary-integration.md).

**Own** · `internal/runner/` and runner tests.

Activate one background worker per repository on demand. The worker survives
submitter exit and has a race-safe start and idle exit protocol. Claim one job and
hold the builder lease across preflight, checkout, LFS, child execution and
restoration. If main-worktree preflight detects user changes before mutation,
return the job to the head of the queue with its original sequence and report what
blocks it. Recheck at a bounded interval when dispatch is enabled. Reserve recovery
blocks for states in which the runner cannot verify that the builder is safe.
Honor cancellation in each
phase and release source refs after finalization. Use persisted cancellation
requests for cross-process control, with short-interval polling or a local wake-up.
After a crash, use journal evidence and verified process identity to recover a
safe checkout or keep the builder blocked. Recovery clears the block only when
termination and safe checkout can be verified.

**Accept** · Fake ports exercise the full lifecycle, cancellation before launch,
abort during run, safe and unsafe restore, worker reactivation and no dispatch
from unknown state. A pause between jobs and an abort concurrent with completion
cannot allow the following job to start.
