# XQ-37 · First snapshot admission

After an ordinary HEAD job finishes, a worker with this change can yield
during its idle linger. Submit `xq run --snapshot -- PROGRAM ARG...` directly.
The same rule applies to single builders and pools. Upgrading preserves the
queue's pause setting, existing jobs and request IDs.

## Ownership and startup

- The submitter takes `worker-startup.lock` and reads the registered queue
  again. If another client already admitted the first snapshot, the store
  handles admission, replay and request conflicts against that v3 history.
  The submitter probes worker ownership **after** admission and starts a
  worker if the preceding startup failed or the worker exited.
- For a v1 or v2 queue with a worker, the submitter holds an advisory flock
  on `recovery.lock` while waiting for `worker.lock`. Both dispatch loops
  honor the request only between jobs. Active slots finish first. The
  upgrader polls waiting deadlines during the handoff and rearms a displaced
  worker on refusal. An unlocked request file has no effect.
- The yielding worker releases `worker.lock` before waiting for startup to
  settle. A client timeout does not end this wait. The worker holds no
  queue lock during the wait and can still shut down. It then checks for
  work left behind by a disappearing submitter. It must regain
  exclusive ownership and verify the registration before dispatch.
- The first v3 write still requires `worker.lock`. The submitter rechecks
  registration, leases, blocks and maintenance after acquiring it. The store
  also checks for competing maintenance during the write. The child inherits
  the worker and startup locks and must acknowledge readiness and receive
  dispatch permission. No PID lookup, signal or implicit pause is involved
  in asking the previous worker to yield.

Older workers ignore the request. If the owner stays busy or cannot yield
within the lock retry window, the first snapshot is refused. Let the worker
exit before retrying. To stop new dispatch explicitly, use `xq pause`, let
active jobs finish and allow any queued wait deadlines to expire. Use the
upgraded `xq resume` when ready. Older clients cannot read v3.

## Verification

```sh
go test -race -count=1 ./internal/runner ./internal/cli ./internal/store
XQ_E2E_RACE=1 go test -count=1 ./tests/e2e -run 'TestConcurrentFirstSnapshotAdmission|TestSnapshotFormatUpgradeWithReleasedWorkers'
```

The CLI test holds startup until three clients have pinned their inputs
against the same old state. Two share a request ID. Each case must return
two distinct job references, preserve pause, dispatch both jobs and release
all candidate pins. The matrix covers paused queues and lingering HEAD
workers in both builder modes. The compatibility test builds the released
`5ea0939` worker from local Git history. Runner tests cover failed handoffs,
an interrupted requester, active work and paused deadline supervision.
