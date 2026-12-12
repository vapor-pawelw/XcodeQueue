# XQ-50 · Edit clearance while Git owns a checkout

Git can inherit a builder's exclusive checkout lock and outlive its worker.
Even when the queue has no lease or block, a matching lock file alone cannot
prove that the checkout is idle.

## Status and recovery

- Before reporting `ready_to_edit: true`, `xq status` and `xq doctor` check
  the dedicated builder, the main worktree or both pool slots. The check
  follows Git verification and any queue refresh. A paused queue with a
  running job or maintenance lease already denies edit clearance. Normal
  checkout activity under that lease does not trigger a lock warning.
- A busy lock produces a temporary `checkout_activity_unverified` diagnostic.
  Status stays readable, doctor exits nonzero and the affected builder
  reports blocked. In a pool the other slot keeps its own health. The
  diagnostic leaves the queue and registration unchanged.
- Idle `xq recover` also checks every checkout lock before reporting success,
  even on an unpaused queue. Live workers, recorded recovery evidence and
  maintenance continue through their existing checks. Pool verification
  remains usable by cleanup while it owns the checkout locks.

Wait for Git to finish and check `xq status` again before editing. A lock
warning alone clears when the owner exits. A recorded block still requires
`xq recover`. Keep the original lock file in place.

## Read-only probe

Open the existing file read-only without following a symlink. Verify its
identity and try a shared, nonblocking flock. Concurrent reports can share
the lock. Recheck the directory entry and close the descriptor immediately.
This is a point-in-time check and does not reserve the checkout for edits.
An unbound legacy queue can have no lock yet. Inspection and idle recovery
leave it unbound and check any lock that already exists.

## Focused checks

```sh
go test -p 2 -race ./internal/checkoutlock -run '^TestProbeIdle'
go test -p 2 -count=1 ./tests/e2e -run '^Test(EditClearance|SingleBuilderUpgradeFromReleasedCLI)'
```

The macOS CLI fixtures keep a Git process alive on stdin after it inherits
each lock in turn. They also pause a build during a Git filter to verify that
diagnostics and recovery leave the worker in control.
