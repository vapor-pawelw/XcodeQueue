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

The hidden worker subcommand runs until the worker is idle:

```go
ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
defer stop()
if err := r.Serve(ctx, stateDir); err != nil { /* print to stderr, exit 1 */ }
```

- `ExecSpawner` starts the worker as a new session leader with stdin from
  `/dev/null`, its working directory in the state directory and stdout and
  stderr appended to `<StateDir>/worker.log`. The log is rotated to
  `worker.log.1` above 1 MiB. With a nil `Env` the worker inherits the
  activating client's environment, which the process supervisor filters
  through its build allowlist.
- `Serve` returns nil when another worker already holds the queue or when it
  becomes idle. On SIGTERM it stops an active child, restores the builder and
  finalizes the job before returning. A worker killed with SIGKILL leaves a
  journaled lease. The next worker or `xq recover` recovers that lease.
- `Activate` returns as soon as a worker holds `<StateDir>/worker.lock`, or
  when the spawned worker exits cleanly. It never promises dispatch.
- `Recover` returns `ports.ErrRecoveryUnsafe` with the block reason and hint
  when verification fails. After a successful recovery it activates a worker
  if dispatch is possible.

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
| `worker.lock` | flock held by the live worker or by an active `xq recover` |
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

### Pending target-Mac validation (XQ-19)

- No real Bazel/Steve `ToolCheck` exists. A cancelled, killed or interrupted job
  that involved a daemon tool remains `process_unverified` until a tool-specific
  check is configured in `process.Options.ToolChecks`. `xq recover` cannot clear
  it before then.
- Real Git LFS materialization and restoration under the runner, plus
  `xcodebuild` cancellation behavior, have only been tested with fixtures.
- Detached worker behavior across terminal, agent-client and login-session
  exit has been verified from a test process, not from real agent clients.
