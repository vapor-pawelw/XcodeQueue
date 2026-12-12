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
	// Spawner starts detached workers for Activate and after Recover. It
	// may be nil in the worker process itself.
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
		return r.startWorker(ctx, spawner, reg, lock, startup)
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

func (r *Runner) serve(ctx context.Context, stateDir string, lock *workerLock, beforeDispatch func() error) error {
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
	for {
		writeWorkerPID(stateDir)
		w := &worker{r: r, store: st, stateDir: stateDir}
		err := w.serve(ctx, beforeDispatch)
		beforeDispatch = nil // The handoff only applies to the first ownership.
		if r.hooks.beforeRelease != nil && err == nil {
			r.hooks.beforeRelease()
		}
		yielding := err == nil && upgradeRequested(stateDir)
		removeWorkerPID(stateDir)
		lock.release()
		if err != nil || ctx.Err() != nil {
			return err
		}
		if r.hooks.afterRelease != nil {
			r.hooks.afterRelease()
		}
		if yielding {
			// Never wait for startup while holding worker.lock. Let the
			// upgrader finish or disappear before looking for work it may
			// have left behind. Even on timeout, do the normal recheck.
			startup, _ := r.waitForStartup(ctx, stateDir)
			startup.release()
		}
		// Recheck after release so an activation that saw the lock held is
		// not lost. Admission precedes that activation's probe.
		snap, err := st.Snapshot(ctx)
		if err != nil || !needsWorker(snap) {
			return err
		}
		if len(snap.Slots) != 0 {
			if requested, err := recoveryRequested(stateDir); requested || err != nil {
				return err
			}
		}
		lock, ok, err = acquireLock(ctx, stateDir, r.opts.LockRetry)
		if err != nil || !ok {
			return err
		}
	}
}

// Recover implements ports.Worker.
func (r *Runner) Recover(ctx context.Context, reg model.Registration) error {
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
	active, blocked := false, false
	for _, slot := range snap.BuilderSlots() {
		active = active || slot.Active != nil
		blocked = blocked || slot.Block != nil
	}
	if !active && snap.Maintenance == nil && !blocked {
		for i := range snap.Slots {
			if err := r.VerifyPoolSlot(ctx, reg, i); err != nil {
				return fmt.Errorf("%w: %s: %v", ports.ErrRecoveryUnsafe, model.SlotID(i), err)
			}
		}
		return nil
	}

	var lock, reservation *workerLock
	var ok bool
	if blocked && len(snap.Slots) != 0 {
		reservation, ok, err = tryNamedLock(dir, recoveryLockName)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: another recovery session already owns the queue", ports.ErrRecoveryUnsafe)
		}
		defer reservation.release()
	}
	if !blocked {
		// A live worker owns its lease and recovers stale maintenance
		// itself; only state left without a worker needs recovery here.
		if lock, ok, err = tryLock(dir); err == nil && !ok {
			if snap.Maintenance != nil && snap.Maintenance.PoolSetupLock.Inode != 0 {
				return fmt.Errorf("%w: the queue is held for builder pool setup", ports.ErrRecoveryUnsafe)
			}
			return nil
		}
	} else {
		// Wait for the worker and any unrelated slot to yield ownership.
		lock, ok, err = acquireLock(ctx, dir, r.opts.RecoverLockWait)
		if err == nil && !ok {
			err = fmt.Errorf("%w: the queue worker is still running; retry xq recover when it is idle", ports.ErrRecoveryUnsafe)
		}
	}
	if err != nil {
		return err
	}
	defer func() {
		lock.release()
		reservation.release()
		r.activateIfNeeded(ctx, st, reg)
	}()

	w := &worker{r: r, store: st, stateDir: dir, reg: reg}
	if err := w.checkRegistration(ctx); err != nil {
		return err
	}
	if err := w.recoverStale(ctx); err != nil {
		return err
	}
	after, err := st.Snapshot(ctx)
	if err != nil {
		return err
	}
	if m := after.Maintenance; m != nil && m.PoolSetupLock.Inode != 0 {
		err := w.verifySetupIdle(ctx, *m)
		if err == nil {
			err = errors.New("builder pool setup owner is still live or could not be verified")
		}
		return fmt.Errorf("%w: builder pool setup still holds dispatch: %v", ports.ErrRecoveryUnsafe, err)
	}
	return w.recoverBlock(ctx)
}

// activateIfNeeded applies the release rule for callers other than a worker.
func (r *Runner) activateIfNeeded(ctx context.Context, st ports.Store, reg model.Registration) {
	ctx = context.WithoutCancel(ctx)
	snap, err := st.Snapshot(ctx)
	if err != nil || !needsWorker(snap) || r.deps.Spawner == nil {
		return
	}
	if err := r.Activate(ctx, reg); err != nil {
		r.opts.Logf("activate worker after recovery: %v", err)
	}
}

// needsWorker reports whether queued work requires a live worker: dispatch
// is enabled, or a waiting deadline needs expiring.
func needsWorker(snap model.QueueSnapshot) bool {
	if snap.Block != nil {
		return false
	}
	dispatch := snap.CanDispatch()
	if snap.Maintenance != nil && !snap.Paused {
		dispatch = true // The owner will release it, or the worker will recover it.
	}
	for _, j := range snap.Jobs {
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
	return !upgradeRequested(snap.Registration.Repository.StateDir)
}

func findJob(snap model.QueueSnapshot, id string) *model.Job {
	for i := range snap.Jobs {
		if snap.Jobs[i].ID == id {
			return &snap.Jobs[i]
		}
	}
	return nil
}
