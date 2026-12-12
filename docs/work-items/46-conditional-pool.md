# XQ-46 · Conditional builder pool setup

Use the command that matches the setup the user confirmed. A previous
`xq status` or `xq doctor` result can become stale before confirmation.

- `xq init --builder-pool --if-unregistered` creates a new pool only when
  both the registration and queue state are absent. An incomplete registration,
  an existing pool and even an empty single-builder queue all prevent creation.
- `xq init --builder-pool --if-paused-single` upgrades an existing, paused
  single dedicated builder. Pause with `xq pause` and let the worker exit.
  The upgrade keeps dispatch paused, retains the first worktree and preserves
  jobs, public references, pins, logs and request IDs.
- The flags are mutually exclusive and require `--builder-pool`. A refusal
  exits nonzero. Read the diagnostic, refresh `xq doctor` and `xq status`,
  then confirm the current choice. Never retry without the precondition
  automatically, including when an older CLI rejects the flag.

Ordinary `xq init` and `xq init --builder-pool` keep their existing behavior.
The latter can still promote an empty unpaused dedicated queue and succeeds
again on an existing pool. Neither conditional command changes a main-worktree
registration or treats an existing pool as a successful transition.

## Concurrency and recovery

Fresh setup holds the registration lock through pool creation. It checks for
orphaned state before creating a worktree and writes the first queue revision
with maintenance already reserved.

A paused upgrade releases the registration lock before taking worker ownership
so legacy registration migration can acquire it under the worker lock. Setup
rejects an active job, maintenance lease, blocked builder or unverified checkout
before requesting worker ownership. A queued deadline does not authorize a
refused command to recover a crashed worker. For interrupted work, inspect
`xq status` and run `xq recover`.

Both ordinary and conditional upgrades of an existing queue hold
`worker-startup.lock` while taking worker ownership, rechecking registration
and requesting maintenance. The reservation transaction checks
registration, single-builder layout, pause and builder availability. A resume
that wins first prevents reservation, even on an empty queue. On refusal,
setup releases worker ownership before startup so the winning client can
launch the worker in its own environment. A yielding worker can resume
supervising existing deadlines.

After reservation, `xq resume` refuses while the upgrade holds
`pool-pause.lock`. The startup and queue state locks remain available during
Git operations, and setup supervises queued deadlines.
When the setup process exits, its pause lock is released automatically. The
existing durable checkout evidence still controls recovery after interruption.
Promotion checks pause again in case an older CLI cleared it. If Git already
created the second worktree, setup leaves it for inspection and a verified
retry, following the [pool recovery contract](28-builder-pool.md).
The registration and queue formats are unchanged.

## Verification

Run the conditional tests on macOS with disposable Git worktrees and homes.

```sh
go test -p 2 -race ./internal/cli ./internal/store -run '^TestConditionalPool'
XQ_E2E_RACE=1 go test -p 2 -race ./tests/e2e -run '^TestConditionalPool'
```
