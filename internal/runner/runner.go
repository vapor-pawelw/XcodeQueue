package runner

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// Deps are the component ports the runner composes.
type Deps struct {
	Repository ports.Repository
	OpenStore  func(stateDir string) (ports.Store, error)
	Checkout   ports.Checkout
	Assets     ports.Assets
	Process    ports.Process
	// Spawner starts detached workers for activation, recovery and shutdown
	// handoffs. A nil spawner cannot start a required replacement.
	Spawner Spawner
	// BuilderHead returns the commit checked out in the builder. It verifies
	// a builder after a maintenance lease. Nil uses Git.
	BuilderHead func(ctx context.Context, builder model.Builder) (string, error)
}

// Checkpoint names a point in a job's lifecycle passed to Options.Checkpoint.
type Checkpoint string

const (
	CheckpointClaimed Checkpoint = "claimed" // Before preflight.
	CheckpointStaged  Checkpoint = "staged"  // After staging, before LFS materialization.
	CheckpointLaunch  Checkpoint = "launch"  // Before launch intent is journaled.
	CheckpointRestore Checkpoint = "restore" // Before restoration (uncancellable context).
)

// Options tune the runner. Zero values select the defaults.
type Options struct {
	PollInterval       time.Duration // Queue polling, including wait deadlines during builds. Default 1s.
	CancelPollInterval time.Duration // Persisted cancellation and output polling. Default 200ms.
	RecheckInterval    time.Duration // Retry after a busy builder. Default 5s.
	IdleTimeout        time.Duration // Linger with an empty queue. Default 30s.
	ActivateTimeout    time.Duration // Bound worker startup and waits for another startup. Default 10s.
	LockRetry          time.Duration // Worker lock retry at startup and after release. Default 2s.
	RecoverLockWait    time.Duration // Recover's wait for a worker to exit. Default 30s.
	RestoreTimeout     time.Duration // Bound on one restoration. Default 15m.
	StoreTimeout       time.Duration // Bound on one durable state write. Default 15s.

	// RequiredPaths selects the LFS paths for a job. Nil, or a nil result,
	// checks every LFS path of the staged commit. An error fails the job
	// before launch. See StateRequiredPaths.
	RequiredPaths func(ctx context.Context, reg model.Registration, job model.Job) ([]string, error)

	// Checkpoint is called at lifecycle points with the job's cancellable
	// context (fresh for CheckpointRestore). It lets an integration fixture
	// hold a job at a deterministic point; see BarrierCheckpoint.
	Checkpoint func(ctx context.Context, jobID string, cp Checkpoint)

	Logf     func(format string, args ...any) // Default: standard error.
	Now      func() time.Time
	NewToken func() string
}

// Runner implements ports.Worker and the worker process entry point.
type Runner struct {
	deps  Deps
	opts  Options
	hooks testHooks
}

// testHooks inject interleavings in tests.
type testHooks struct {
	beforeRelease func() // Worker decided to exit and still holds the lock.
	afterRelease  func() // Worker released the lock, before its recheck.
	afterFinalize func(model.Job)
}

var _ ports.Worker = (*Runner)(nil)

// New validates the dependencies and applies option defaults.
func New(deps Deps, opts Options) (*Runner, error) {
	if deps.Repository == nil || deps.OpenStore == nil || deps.Checkout == nil ||
		deps.Assets == nil || deps.Process == nil {
		return nil, errors.New("runner requires repository, store, checkout, assets and process ports")
	}
	if deps.BuilderHead == nil {
		deps.BuilderHead = gitHead
	}
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&opts.PollInterval, time.Second)
	def(&opts.CancelPollInterval, 200*time.Millisecond)
	def(&opts.RecheckInterval, 5*time.Second)
	def(&opts.IdleTimeout, 30*time.Second)
	def(&opts.ActivateTimeout, 10*time.Second)
	def(&opts.LockRetry, 2*time.Second)
	def(&opts.RecoverLockWait, 30*time.Second)
	def(&opts.RestoreTimeout, 15*time.Minute)
	def(&opts.StoreTimeout, 15*time.Second)
	if opts.Logf == nil {
		logger := log.New(os.Stderr, "xq worker: ", log.LstdFlags|log.LUTC)
		opts.Logf = logger.Printf
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.NewToken == nil {
		opts.NewToken = func() string { return "lease-" + rand.Text() }
	}
	return &Runner{deps: deps, opts: opts}, nil
}

// Activate implements ports.Worker.
func (r *Runner) Activate(ctx context.Context, reg model.Registration) error {
	if err := r.activate(ctx, reg); err != nil {
		return fmt.Errorf("%w: %v", ports.ErrWorkerUnavailable, err)
	}
	return nil
}

func (r *Runner) activate(ctx context.Context, reg model.Registration) error {
	dir := reg.Repository.StateDir
	startup, err := r.waitForStartup(ctx, dir)
	if err != nil {
		return err
	}
	defer startup.release()
	lock, available, err := tryLock(dir)
	if err != nil || !available {
		return err
	}
	if spawner, ok := r.deps.Spawner.(handoffSpawner); ok {
		defer lock.release()
		return r.startWorker(ctx, spawner, reg, lock, startup, nil)
	}
	lock.release()
	if r.deps.Spawner == nil {
		return errors.New("no worker spawner is configured")
	}
	exited, err := r.deps.Spawner.Spawn(ctx, reg)
	if err != nil {
		return err
	}
	timeout := time.NewTimer(r.opts.ActivateTimeout)
	defer timeout.Stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-exited:
			// A clean exit means the worker found nothing to dispatch or
			// deferred to another worker that took the lock.
			if err != nil {
				return fmt.Errorf("worker exited during startup: %v; see %s", err, WorkerLogPath(dir))
			}
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-timeout.C:
			return fmt.Errorf("worker did not start within %s; see %s", r.opts.ActivateTimeout, WorkerLogPath(dir))
		case <-tick.C:
			if held, err := lockHeld(dir); err != nil || held {
				return err
			}
		}
	}
}

// Serve runs the worker for the queue in stateDir until it becomes idle or
// ctx ends. It returns nil when another worker owns the queue. A job active
// when ctx ends is stopped, restored and finalized before Serve returns.
func (r *Runner) Serve(ctx context.Context, stateDir string) error {
	return r.serve(ctx, stateDir, nil, nil)
}

func (r *Runner) serve(ctx context.Context, stateDir string, lock *workerLock, beforeDispatch func() error) (result error) {
	st, err := r.deps.OpenStore(stateDir)
	if err != nil {
		lock.release()
		return err
	}
	var ok bool
	if lock == nil {
		lock, ok, err = acquireLock(ctx, stateDir, r.opts.LockRetry)
		if err != nil || !ok {
			if err == nil {
				r.opts.Logf("another worker owns %s", stateDir)
			}
			return err
		}
	}
	// Shutdown can interrupt a recovery read or the post-release recheck.
	// Only a worker granted permission to dispatch can start a replacement.
	var granted model.Registration
	defer func() {
		if ctx.Err() != nil && granted.Repository.StateDir != "" && (result == nil || errors.Is(result, ctx.Err())) {
			result = r.activateAfterRelease(ctx, st, granted, true)
		}
	}()
	for {
		writeWorkerPID(stateDir)
		w := &worker{r: r, store: st, stateDir: stateDir}
		err := w.serve(ctx, func() error {
			if beforeDispatch != nil {
				if err := beforeDispatch(); err != nil {
					return err
				}
				beforeDispatch = nil // The handoff only applies to the first ownership.
			}
			granted = w.reg
			return nil
		})
		if r.hooks.beforeRelease != nil && err == nil {
			r.hooks.beforeRelease()
		}
		yielding, _ := recoveryRequested(stateDir)
		removeWorkerPID(stateDir)
		lock.release()
		if err != nil || ctx.Err() != nil {
			return err
		}
		if r.hooks.afterRelease != nil {
			r.hooks.afterRelease()
		}
		if yielding {
			r.waitForUpgrade(ctx, stateDir)
		}
		// Recheck after release so an activation that saw the lock held is
		// not lost. Admission precedes that activation's probe.
		snap, err := st.Snapshot(ctx)
		if err != nil || !needsWorker(snap) {
			return err
		}
		if requested, err := recoveryRequested(stateDir); requested || err != nil {
			return err
		}
		lock, ok, err = acquireLock(ctx, stateDir, r.opts.LockRetry)
		if err != nil || !ok {
			return err
		}
	}
}

// Recover implements ports.Worker.
func (r *Runner) Recover(ctx context.Context, reg model.Registration) error {
	return r.recover(ctx, reg, nil)
}

// Recheck retries only the selected completed job's process block. It
// never removes a pause, recovers an orphan or visits another slot's block.
func (r *Runner) Recheck(ctx context.Context, reg model.Registration, jobID, token string, location ports.BazelLocation) error {
	return r.recover(ctx, reg, &recheckTarget{jobID: jobID, token: token, bazelLocation: location})
}

func (r *Runner) recover(ctx context.Context, reg model.Registration, target *recheckTarget) (err error) {
	dir := reg.Repository.StateDir
	st, err := r.deps.OpenStore(dir)
	if err != nil {
		return err
	}
	snap, err := st.Snapshot(ctx)
	if err != nil {
		return err
	}
	if snap.Registration != reg {
		return fmt.Errorf("%w: queue state at %s differs from the builder registration", ports.ErrRegistrationConflict, dir)
	}
	if target != nil {
		if _, err := target.slot(snap); err != nil {
			return err
		}
	}
	active, blocked := false, false
	for _, slot := range snap.BuilderSlots() {
		active = active || slot.Active != nil
		blocked = blocked || slot.Block != nil
	}
	if !active && snap.Maintenance == nil && !blocked {
		// A paused worker can die without a lease. Its deadlines still
		// need supervision if verification is slow or a checkout is dirty.
		var timerErr error
		if snap.Paused && needsWorker(snap) {
			timerErr = r.Activate(ctx, reg)
		}
		if len(snap.Slots) == 0 {
			if err := r.checkSingleRegistration(ctx, reg); err != nil {
				return errors.Join(err, timerErr)
			}
		}
		if timerErr == nil {
			// A timer may have been admitted or lost during checkout
			// inspection. Both a single builder and a pool can be busy.
			// On refusal the CLI won't reach its dispatch recheck.
			defer func() {
				if errors.Is(err, ports.ErrRecoveryUnsafe) {
					err = errors.Join(err, r.activatePending(ctx, st, reg, hasWaitingDeadline))
				}
			}()
		}
		for i := range snap.Slots {
			if err := r.VerifyPoolSlot(ctx, reg, i); err != nil {
				return errors.Join(fmt.Errorf("%w: %s: %v", ports.ErrRecoveryUnsafe, model.SlotID(i), err), timerErr)
			}
		}
		// Check every lock after the slower Git checks. VerifyPoolSlot is
		// also used by maintenance while it already owns these locks.
		for i := range snap.BuilderSlots() {
			if err := r.deps.Repository.CheckIdleLock(ctx, snap, i); err != nil {
				return errors.Join(fmt.Errorf("%w: %s: %w", ports.ErrRecoveryUnsafe, model.SlotID(i), err), timerErr)
			}
		}
		if !snap.Paused && needsWorker(snap) {
			return r.Activate(ctx, reg)
		}
		return timerErr
	}

	w := &worker{r: r, store: st, stateDir: dir, reg: reg}
	// A starter also holds worker.lock before it has permission to
	// recover an orphan. Wait for the handshake before probing ownership.
	startup, err := r.waitForStartup(ctx, dir)
	if err != nil {
		return fmt.Errorf("%w: %v", ports.ErrWorkerUnavailable, err)
	}
	lock, ok, err := tryLock(dir)
	startup.release()
	if err != nil {
		return err
	}
	if !ok && !blocked {
		// A live worker owns its active job. Maintenance has an independent
		// owner. If that owner died, ask the polling worker to yield and
		// recheck the evidence under the worker lock.
		m := snap.Maintenance
		if m == nil {
			if len(snap.Slots) == 0 {
				return r.checkSingleRegistration(ctx, reg)
			}
			return nil
		}
		if gone, err := w.ownerGone(ctx, m.Owner); err != nil || !gone {
			return fmt.Errorf("%w: maintenance process %d is still live or could not be verified", ports.ErrRecoveryUnsafe, m.Owner.PID)
		}
	}
	defer func() {
		// Once we own the lock, a concurrent submitter can rely on us to
		// recover a lease that still prevents its job from being claimed.
		interrupted := ok && ctx.Err() != nil
		err = errors.Join(err, r.activateAfterRelease(ctx, st, reg, interrupted))
	}()
	if !ok {
		// Wait for the worker and any unrelated slot to yield ownership.
		lock, ok, err = requestWorkerLock(ctx, dir, r.opts.RecoverLockWait)
		if err != nil {
			return err
		}
		if !ok {
			if target != nil {
				return fmt.Errorf("%w: the queue worker is still running. Check xq status", ports.ErrRecoveryUnsafe)
			}
			return fmt.Errorf("%w: the queue worker is still running; retry xq recover when it is idle", ports.ErrRecoveryUnsafe)
		}
	}
	defer lock.release()

	if target != nil {
		return w.recheckBlock(ctx, *target)
	}

	// Registration can involve slow Git checks while new admissions
	// already see our lock. Keep the timer's registration immutable while
	// checkRegistration fills in the live builder and slot identities.
	timer := *w
	stopPolling := timer.pollWaiting(ctx)
	err = w.checkRegistration(ctx)
	stopPolling()
	if err != nil {
		return err
	}
	if err := w.recoverStale(ctx); err != nil {
		return err
	}
	after, err := st.Snapshot(ctx)
	if err != nil {
		return err
	}
	if m := after.Maintenance; m != nil {
		if m.PoolSetupLock.Inode == 0 {
			return fmt.Errorf("%w: maintenance process %d is still live or could not be verified", ports.ErrRecoveryUnsafe, m.Owner.PID)
		}
		err := w.verifySetupIdle(ctx, *m)
		if err == nil {
			err = errors.New("builder pool setup owner is still live or could not be verified")
		}
		return fmt.Errorf("%w: builder pool setup still holds dispatch: %v", ports.ErrRecoveryUnsafe, err)
	}
	return w.recoverBlock(ctx, after)
}

func (r *Runner) activateAfterRelease(ctx context.Context, st ports.Store, reg model.Registration, interruptedOwner bool) error {
	return r.activatePending(ctx, st, reg, func(snap model.QueueSnapshot) bool {
		// A worker with dispatch permission or an explicit recovery may
		// have stopped before its first recovery read.
		return needsWorker(snap) || interruptedOwner && hasActiveLease(snap)
	})
}

// Use a fresh registration-checked snapshot. A concurrent submission may
// have seen our lock, and the original caller may already be cancelled.
func (r *Runner) activatePending(ctx context.Context, st ports.Store, reg model.Registration, needed func(model.QueueSnapshot) bool) error {
	ctx = context.WithoutCancel(ctx)
	readCtx, cancel := context.WithTimeout(ctx, r.opts.StoreTimeout)
	defer cancel()
	snap, err := st.Snapshot(readCtx)
	if err != nil {
		return err
	}
	if snap.Registration != reg {
		return ports.ErrRegistrationConflict
	}
	if needed(snap) {
		return r.Activate(ctx, reg)
	}
	return nil
}

func hasActiveLease(snap model.QueueSnapshot) bool {
	for _, slot := range snap.BuilderSlots() {
		if slot.Active != nil {
			return true
		}
	}
	return false
}

func hasWaitingDeadline(snap model.QueueSnapshot) bool {
	return hasWaitingWork(snap, false)
}

// needsWorker reports whether queued work requires a live worker: dispatch
// is enabled, or a waiting deadline needs expiring.
func needsWorker(snap model.QueueSnapshot) bool {
	dispatch := snap.CanDispatch()
	if snap.Maintenance != nil && !snap.Paused {
		dispatch = true // The owner will release it, or the worker will recover it.
	}
	return hasWaitingWork(snap, dispatch)
}

func hasWaitingWork(snap model.QueueSnapshot, dispatch bool) bool {
	for i := range snap.Jobs {
		j := &snap.Jobs[i]
		if j.Phase == model.PhaseQueued && (dispatch || j.Request.WaitTimeout > 0) {
			return true
		}
	}
	return false
}

// canLinger reports whether an idle worker should wait for new submissions.
func canLinger(snap model.QueueSnapshot) bool {
	if snap.Paused || snap.Maintenance != nil {
		return false
	}
	for _, slot := range snap.BuilderSlots() {
		if slot.Block != nil {
			return false
		}
	}
	for _, j := range snap.Jobs {
		if j.Phase == model.PhaseQueued {
			return false
		}
	}
	return true
}

func findJob(snap model.QueueSnapshot, id string) *model.Job {
	for i := range snap.Jobs {
		if snap.Jobs[i].ID == id {
			return &snap.Jobs[i]
		}
	}
	return nil
}
