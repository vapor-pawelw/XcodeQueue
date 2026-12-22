# Background runner and builder lease

`runner.Runner` implements `ports.Worker` (`Activate`, `Recover`) for the CLI and
`Serve`, the entry point of the detached worker process. The package comment in
`doc.go` describes the worker lifetime, lease, cancellation and recovery
protocols.

## XQ-17 composition

Build one runner and use it for both the CLI handlers and the hidden worker
subcommand:

```go
supervisor := process.New(process.Options{})
r, err := runner.New(runner.Deps{
	Repository: repo, // repository.New("", "")
	OpenStore:  func(dir string) (ports.Store, error) { return store.New(dir) },
	Checkout:   checkout.New(),
	Assets:     assets.Materializer{},
	Process:    supervisor,
	Spawner: runner.ExecSpawner{
		Command: func(reg model.Registration) (string, []string, error) {
			exe, err := os.Executable()
			return exe, []string{"__worker", reg.Repository.StateDir}, err
		},
	},
}, runner.Options{
	RequiredPaths: runner.StateRequiredPaths, // optional, see below
})
handlers := cli.New(repo, openStore, r, supervisor)
```

The hidden worker subcommand selects the entry point based on
`runner.InheritWorkerLockFlag` in its arguments.

```go
ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
defer stop()
serve := r.Serve
if inheritWorkerLock {
	serve = r.ServeInherited
}
if err := serve(ctx, stateDir); err != nil { /* print to stderr, exit 1 */ }
```

- `ExecSpawner` starts the worker as a new session leader with stdin from
  `/dev/null`, its working directory in the state directory and stdout and
  stderr appended to `<StateDir>/worker.log`. The log is rotated to
  `worker.log.1` above 1 MiB. With a nil `Env` the worker inherits the
  activating client's environment, which the process supervisor filters
  through its build allowlist.
- `Activate` serializes startup. A new detached worker acknowledges the
  inherited locks and registration before the parent allows dispatch.
  Activation can succeed even when dispatch is paused or blocked.
- SIGTERM stops active children. The worker keeps polling while it drains all
  slots, verifies restoration and finalizes each job. After releasing the
  worker lock it starts a replacement if queued work or interrupted orphan
  recovery needs one. A child denied dispatch permission cannot start a
  replacement. Use `xq pause` to hold dispatch across worker changes.
- SIGKILL leaves any active leases for the next worker or `xq recover`.
  Recovery waits for startup to settle before treating a locked active
  lease as owned. It refuses to clear an unverified block or a live
  maintenance lease. Recovery restarts paused timers before checking idle
  pool slots and checks again for late admissions. Even if a dirty slot
  fails verification, pending deadlines still get a worker. Recovery
  preserves pause. In an unpaused pool, eligible slots can keep working.

### Waiting deadlines and ownership

The worker checks waiting deadlines every `PollInterval`, including during
the startup sweep of old job refs and while a single builder or the entire
pool is blocked. Only queued jobs whose deadlines have arrived time out.
They release their pins after the terminal state write.
The blocked job retains its journal and pin until explicit recovery succeeds.
When no dispatch is possible and no waiting deadlines remain, the worker exits
without lingering.

Recovery, pool setup, snapshot upgrades and `resume --fresh-worker` can
request the worker lock. A cooperating worker stops taking new jobs and
yields after its active slots finish. A suspended or older worker that
retains the lock still prevents the
operation. The new owner keeps polling deadlines during registration and
checkout verification, pool provisioning and snapshot handoff. An interrupted
recovery hands outstanding leases to a replacement worker after releasing
its lock. A refused snapshot upgrade can restart a displaced timer, but it
leaves an orphaned lease for explicit recovery. Recovery and pool setup
report a failed worker restart even if the repair or promotion already committed.
After correcting the startup problem, retry `xq recover` to restart waiting
deadlines without clearing pause. If a committed snapshot upgrade cannot start
its compatible worker, inspect `worker.log` and use the upgraded `xq resume`
when ready to dispatch.

For `resume --fresh-worker`, both the original check and the final dispatch
transaction require a paused, idle queue with every slot verified. When
jobs are waiting, the invoking executable starts a worker with the inherited
locks. After its readiness acknowledgement, the parent probes the checkout
locks, commits resume and grants permission to dispatch. A refusal before
resume leaves pause intact and rechecks waiting deadlines. Empty queues
release the worker lock so the next submitter supplies the build environment.

### Required LFS paths

`Options.RequiredPaths` delivers the explicit LFS path configuration to
`ports.AssetRequest.RequiredPaths`. Nil checks every LFS path of the staged
commit. `runner.StateRequiredPaths` reads `<StateDir>/lfs-required-paths`, one
repo-relative path per line with `#` comments. If the file is missing, it checks
every LFS path. If the file contains no paths, it skips the LFS check. An invalid
file fails the job before launch with `asset_config_invalid`. XQ-17 can supply a
different source with the same signature.

## Files in the state directory

| File | Purpose |
| --- | --- |
| `worker.lock` | Exclusive ownership for dispatch, recovery, pool setup or a format upgrade |
| `recovery.lock` | Request for the current worker to yield between jobs |
| `worker-startup.lock` | Serializes activation through the readiness handshake |
| `worker.pid` | Informational PID of the lock holder; can be stale after a crash |
| `worker.log` | Detached worker output when started by `ExecSpawner` |
| `runner-pins.json` | Highest sequence whose source refs are released; bounds the startup ref sweep |
| `lfs-required-paths` | Optional input to `StateRequiredPaths` |

## Job diagnostics

The runner adds these diagnostic codes to job and block records:

| Code | Meaning |
| --- | --- |
| `builder_busy`, `builder_unavailable` | Preflight failed without mutation. The job is requeued at its position and rechecked every `RecheckInterval`. |
| `stage_failed`, `assets_missing`, `asset_check_failed`, `asset_config_invalid`, `launch_failed` | The job failed before launch. The builder was restored. |
| `worker_stopped`, `worker_interrupted` | The worker stopped or crashed while holding the job. |
| `restore_failed`, `process_live`, `process_unverified`, `maintenance_interrupted` | Block reasons. The builder stays blocked and the job ref stays pinned. |

## XQ-18 deterministic end-to-end hooks

- **Barriers.** `Options.Checkpoint = runner.BarrierCheckpoint(dir)` holds a job
  at `claimed`, `staged`, `launch` or `restore` while `<dir>/hold-<checkpoint>`
  exists. It writes `<dir>/reached-<checkpoint>-<jobID>` first. A hold ends when
  the file is removed or the job is cancelled, except at `restore`, which is
  uncancellable. XQ-17 should wire this to an opt-in environment variable,
  such as `XQ_TEST_BARRIER_DIR`. For cancellation during staging, create
  `hold-staged`, submit, wait for the `reached-staged-*` marker and run
  `xq cancel`.
- **Timing.** The default timings are a 1s idle poll, 200ms cancellation poll,
  5s busy recheck and 30s idle linger. Tests are faster if XQ-17 exposes
  opt-in overrides for `Options` durations, such as environment variables read
  only by the worker subcommand.
- **Worker death.** Read `worker.pid`, kill the worker with `SIGKILL` and wait
  until `worker.lock` can be locked. The child keeps running in its own
  session. Recovery inspects it and never signals it. The builder stays
  blocked with `process_live` until the child exits and `xq recover` verifies
  that it stopped.
- **Ref release ordering.** A job becomes terminal before its
  `refs/xcodequeue/jobs/<id>` ref is deleted. Poll for the ref's removal
  instead of checking it immediately after `xq wait` returns.
- **Race builds.** Race-instrumented binaries sleep for 1s at exit unless
  `GORACE=atexit_sleep_ms=0` is set.

## Verification

`go test -race ./internal/runner` covers these behaviors:

- Fake ports exercise the full lifecycle, failures and timeouts.
- Cancellation is tested at each pre-launch point, during an asset check and
  during a run, including abort-and-pause.
- Restoration is tested in safe, unsafe and unverified-process cases.
- Tests cover busy-builder requeue and recheck, worker reactivation, coalesced
  activation and both orderings of the idle-exit race.
- Every crash journal state recovers, and no dispatch happens from corrupt,
  mismatched or blocked state.
- A pause between jobs and an abort concurrent with completion cannot start
  the next job.
- Tests cover stale maintenance leases, wait-timeout expiry and the ref sweep.
- `TestDetachedWorkerSurvivesSubmitter` and `TestWorkerDeathKeepsBuilderBlocked`
  re-execute the test binary as a real detached worker.
- `TestGitIntegration` composes the real repository, store, checkout, assets
  and process packages on a temporary Git repository in both builder modes.

Run the detached binary regressions on macOS with disposable homes and Git
repositories.

```sh
XQ_E2E_RACE=1 go test -count=1 ./tests/e2e -run 'Deadline'
```

### Job-scoped process rechecks

`xq recheck JOB --if-block TOKEN` reuses recovery's worker lock, deadline
polling, process inspection, checkout restoration and pin release. It
matches the block before requesting the lock and again after acquisition.
It skips orphan recovery, maintenance and unrelated slots. A completed
command with unverified processes may receive a token. A failed
helper-only recheck requires `escaped_processes`, a matching launch
record, no remaining activity and no daemon evidence. The same targeted
check can verify a recorded Bazel or Bazelisk client against an idle or
retired server regardless of the executable that launched the build.
The result remains failed. A failed daemon check is recorded separately
from an ordinary helper block, even when both were observed at exit.
No signal is sent to those processes. The command keeps
the current pause state. Once the worker lock is released, pending work
and waiting deadlines can reactivate a worker.

An older worker may have recorded `tool_activity_unverified` after stopping
a helper left by a completed command. The built-in check verifies the
original Bazel server is idle. If it has since exited, only the targeted
recheck can use [evidence from its output base](../../docs/validation/target-mac.md#checking-a-previously-blocked-checkout).
In that case the supervisor returns a shared startup lock. The runner
holds it through checkout restoration and block removal and releases it
on all return paths. The original job outcome and diagnostic remain in
history.

### Pending target-Mac validation (XQ-19)

- The [persistent Bazel check](../../docs/validation/target-mac.md#persistent-bazel-servers)
  applies to observed client completion. Cancellation, signal termination
  and interrupted launches still require a separate tool verdict. The
  default configuration keeps such uncertain activity blocked.
- Real Git LFS materialization and restoration under the runner, plus
  `xcodebuild` cancellation behavior, have only been tested with fixtures.
- Detached worker behavior across terminal, agent-client and login-session
  exit has been verified from a test process, not from real agent clients.
