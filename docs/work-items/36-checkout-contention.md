# XQ-36 · Brief checkout lock contention

Two concurrent `--snapshot --isolated` builds exposed an intermittent
`slot_unverified` error before launch on macOS. A concurrent fork can briefly
retain another slot's descriptor until exec. The failure log reported
`resource temporarily unavailable` without identifying the lock holder.

## Lock acquisition

- Try the exclusive nonblocking flock immediately. Only `EWOULDBLOCK` starts
  a retry on the same descriptor. Delays start at 1 ms and double up to 10 ms.
  Stop after 250 ms or sooner if the caller cancels or reaches its deadline.
- After a delayed acquisition, compare the held file and the path, without
  following symlinks, with the original device and inode. This also protects
  setup before the slot has a registered identity.
- Persistent contention and unverifiable identities still return
  `checkoutlock.ErrUnverified`. Closing the worker's descriptor leaves any
  inherited Git lock intact. The [pool recovery rules](28-builder-pool.md)
  still prevent dispatch while checkout activity is unverified.

## Verification

A five-second macOS probe ran two goroutines, each acquiring, closing and
checking its own slot lock with `VerifyIdle`. On `01c8095`, slot 2 saw 43
contention errors when slot 1 ran `git rev-parse --git-dir` under its lock
and zero when slot 1 skipped Git. Slot 2 never launched a child. The patched
run with Git reported zero errors.

The pool regression stops two snapshots before launch and holds slot 2's
checkout lock for 60 ms as verification resumes. Both commands must read
their own snapshots and both builders must return to verified idle state.
The package tests also keep a real Git process alive on stdin, exercise
cancellation and deadlines, and replace the lock path during a wait.

```sh
go test -race -count=10 ./internal/checkoutlock
XQ_E2E_RACE=1 go test -race -count=1 ./tests/e2e -run '^TestBuilderPool'
go test ./internal/checkoutlock -run '^$' -bench '^BenchmarkAcquireUncontended$' -benchmem
```
