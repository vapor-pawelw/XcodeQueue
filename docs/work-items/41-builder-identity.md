# XQ-41 · Single-builder checkout identity

A linked worktree can replace a dedicated builder at its registered path and
have the same Git common directory, detached commit and clean index. Restoring
the saved commit into that replacement strands the original checkout and
wrongly tells a paused queue it is safe to edit. Single builders now use
the identity and mutation lock checks from the [builder pool](28-builder-pool.md).

## Ownership and recovery

- Setup records the checkout root, Git administration directory, common Git
  directory and checkout lock by device and inode. The registration also
  fixes the canonical paths and mode. A linked checkout must point back to
  the registered worktree. A main checkout uses the common directory as
  its administration directory.
- New dedicated builders start without checked-out files. Setup checks the
  Git links, creates a private index and installs it with a hard link only if
  there is no index at the destination. Git populates the worktree without
  forcing overwrites. This requires hard-link support inside the Git
  administration directory. Interrupted setup may leave a private
  `xq-setup-*` directory there. Preserve the checkout and inspect the
  registration before retrying.
- The worker loads this binding before dispatch or recovery. It checks the
  real checkout before a Git switch, before asset materialization and launch,
  and before reporting restoration. LFS writes check the opened root itself.
  Git inherits `slot-1.checkout.lock` so an interrupted switch can keep the
  builder unavailable even after the worker exits. Promotion reuses that
  lock and verifies the primary checkout before provisioning slot 2.
- A worktree exchange detected at preflight leaves the untouched job queued.
  A failed restoration retains the journal and job ref, even if the command
  succeeded. An unverified mutation lock blocks dispatch and retains the
  job ref even if cancellation arrives before staging.
- Status and doctor check physical ownership without taking the checkout
  lock. A displaced builder cannot report `ready_to_edit`. Job inspection,
  logs, pause and cancellation remain available through the queue record.
- If a builder was moved, pause the queue and preserve both checkouts. Return
  the **original** worktree and its Git metadata to their registered paths.
  Wait for surviving Git and build activity to stop, then run `xq recover`.
  Recovery still checks the saved checkout and any local changes before
  switching. Recreating a directory or lock at the same path does not restore
  its identity. Repeating `xq init` preserves the recorded binding and
  refuses to recreate a missing registration alongside existing queue state.

## Compatibility

The optional `builder_identity` field lives alongside the registration in
`registration.json`. The queue's registration, job history and public
references keep their existing formats. HEAD-only queues stay on v1,
snapshot queues stay on v3, and existing pool slot identities stay in queue
state. Older binaries ignore the added registration field. Use the upgraded
worker and recovery command for these checks.

The first upgraded worker or pool promotion can bind an older idle queue
under the worker and setup locks. Pending jobs are preserved. For a legacy
dedicated checkout, the Git administration directory must match the name
derived from its repository ID. A previously recorded pool setup identity
takes precedence. Inspection and ordinary re-initialization never enroll an
unbound worktree.

There is no historical inode evidence for a legacy checkout before enrollment.
An active lease, a builder block or maintenance without an existing binding
prevents automatic enrollment. Preserve the state, pins and worktrees for
manual inspection in that case. The checks guard operation boundaries. They
cannot prevent an external process from moving directories while Git or a
build command is already running.

## Regression tests

Run on macOS with Git history available for the released CLI fixture.

```sh
go test ./internal/repository ./internal/checkout ./internal/assets ./internal/runner ./internal/cli
go test -count=1 -timeout=20m ./tests/e2e -run '^Test(SingleBuilder|BuilderPool|SnapshotFormatUpgradeWithReleasedWorkers)'
```

The real-CLI tests exchange same-commit worktrees at deterministic worker
barriers, interrupt the worker during restoration and Git checkout, exchange
the main root while keeping its Git directory, and replace a builder during
LFS materialization and pointer restoration. They check the command, both
checkouts, retained pin, diagnostics, direct recovery and worker restart.
The legacy fixture exercises queued work and an interrupted restore from
the released v1 binary.
