# XQ-49 · Checkout ownership during Git LFS writes

The runner's staging check finishes before the offline LFS scan. A competing
checkout could take the mutation lock in that gap. Replacing the lock file
also leaves an exclusive flock on the old inode while the registered path
names a different file.

## Write boundaries

- Materialization takes the selected builder's [checkout lock](36-checkout-contention.md)
  before discovery and releases it on return, including cancellation and
  failures. The build runs after release. Each pool slot uses its own lock.
- Pointer restoration borrows the checkout owner's locked context. It checks
  that the descriptor is still open and that the registered path still names
  the held inode. It leaves release to the caller.
- After discovery, both operations recheck detached HEAD and open the
  [registered worktree](41-builder-identity.md). Before creating a temporary
  file and again before renaming it over the destination, they check the
  registered directories, HEAD, checkout lock and Git links. This includes
  the linked checkout's `commondir` file, which can redirect Git independently
  of the worktree's `.git` marker. These checks use filesystem metadata so the number of Git processes stays
  independent of the number of LFS paths.

A lost lock stops the batch with `checkoutlock.ErrUnverified`. Missing or
corrupt cache diagnostics already collected remain available. Cancellation
returns the context error. A failed replacement leaves the destination
intact and removes its temporary file. Earlier successful replacements can
remain for normal checkout restoration.

The flock coordinates cooperating writers. The filesystem checks and rename
are separate operations, so an external process can still change a path in
the interval between them.

## Verification

```sh
go test -race -p 2 -count=1 ./internal/assets ./internal/checkoutlock ./internal/checkout ./internal/runner
XQ_E2E_RACE=1 go test -race -p 2 -count=1 ./tests/e2e -run 'LFS|AssetPreflight|BuilderPoolSnapshot'
go test -p 2 ./internal/assets -run '^$' -bench '^BenchmarkLFS$/^preflight$/^all$' -benchtime=3x -benchmem
```

The [20,866-path fixture](../validation/lfs-benchmark.md) now records a real
checkout identity and lock. It measures the write checks with a populated
local cache and the verification path with existing payloads.
