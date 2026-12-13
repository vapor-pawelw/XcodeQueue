package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"xcodequeue/internal/checkoutlock"
	"xcodequeue/internal/cleanup"
	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
	"xcodequeue/internal/worktreeid"
)

// EnablePool provisions a second worktree under a maintenance lease. The
// on-disk registration identity stays unchanged throughout the upgrade.
func (r *Runner) EnablePool(ctx context.Context, reg model.Registration, condition ports.PoolCondition) (err error) {
	repo, ok := r.deps.Repository.(ports.PoolRepository)
	if !ok {
		return errors.New("the repository does not support a builder pool")
	}
	st, err := r.deps.OpenStore(reg.Repository.StateDir)
	if err != nil {
		return err
	}
	pool, ok := st.(ports.PoolStore)
	if !ok {
		return errors.New("the queue store does not support a builder pool")
	}
	// Only unconditional setup can succeed by finding an existing pool.
	// The store rechecks the condition when reserving maintenance.
	var beforeLease model.QueueSnapshot
	alreadyEnabled := func() (bool, error) {
		if condition == ports.PoolIfUnregistered {
			return false, nil // The reservation itself creates the queue.
		}
		snap, err := st.Snapshot(ctx)
		if err != nil {
			return false, err
		}
		if snap.Registration != reg {
			return false, ports.ErrRegistrationConflict
		}
		if len(snap.Slots) != 0 {
			if condition != "" {
				return false, fmt.Errorf("%w: the builder pool is already enabled", ports.ErrRegistrationConflict)
			}
			return true, nil
		}
		if condition == ports.PoolIfPausedSingle {
			if !snap.Paused {
				return false, fmt.Errorf("%w: the single builder must be paused. Run xq pause and wait for the worker to exit", ports.ErrMaintenanceDenied)
			}
			// A refused upgrade must neither intercept a resume's recovery
			// nor start recovery itself because a waiting job has a deadline.
			if !snap.CheckoutVerified || !snap.CanUpgradeState() {
				return false, fmt.Errorf("%w: the paused builder must be idle and verified. Let active jobs and maintenance finish. For interrupted work, run xq recover", ports.ErrMaintenanceDenied)
			}
		}
		beforeLease = snap
		return false, nil
	}
	if done, err := alreadyEnabled(); err != nil || done {
		return err
	}
	dir := reg.Repository.StateDir
	var startup *workerLock
	if condition != ports.PoolIfUnregistered {
		// Both CLI and GUI upgrades borrow worker.lock before reservation.
		// Concurrent resume and recovery must wait for an actual owner.
		// Fresh registration has no queue until maintenance is reserved.
		startup, err = r.waitForStartup(ctx, dir)
		if err != nil {
			return err
		}
	}
	defer func() {
		if startup != nil {
			// Refused before reservation. Release worker.lock first, then
			// let the activating client or a yielding worker take over.
			startup.release()
			return
		}
		err = errors.Join(err, r.activateAfterRelease(ctx, st, reg, false))
	}()
	lock, ok, err := requestWorkerLock(ctx, dir, r.opts.LockRetry)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: a queue worker still owns the queue. Pause dispatch and let the worker exit before retrying xq init --builder-pool. If the worker was suspended, continue it so it can observe the pause", ports.ErrMaintenanceDenied)
	}
	defer lock.release()
	if done, err := alreadyEnabled(); err != nil || done {
		return err
	}
	if condition == ports.PoolIfPausedSingle {
		current, err := repo.ReadRegistration(ctx, reg.Repository)
		if err != nil {
			return err
		}
		if current != reg {
			return ports.ErrRegistrationConflict
		}
	}

	// An older binary cannot become the queue owner during promotion.
	// Establish the checkout lock before recording durable setup intent.
	second := reg.PoolBuilder(1)
	setupCtx, release, err := checkoutlock.Acquire(ctx, second)
	if err != nil {
		return err
	}
	defer func() { release() }()
	identity := checkoutlock.Identity(setupCtx, second)
	second.Identity.Lock = identity
	owner, err := r.deps.Process.LookupIdentity(ctx, os.Getpid())
	if err != nil {
		return fmt.Errorf("identify builder pool setup process: %w", err)
	}
	lease := model.MaintenanceLease{Token: r.opts.NewToken(), Owner: owner, PoolSetupLock: identity}
	w := worker{r: r, store: st, stateDir: dir, reg: reg}
	finish := func() error {
		dctx, cancel := w.durable(ctx)
		defer cancel()
		if err := checkoutlock.VerifyIdle(dctx, second); err != nil {
			return err // Keep the durable setup lease for recovery.
		}
		err := st.EndMaintenance(dctx, lease.Token, ports.SafetyResult{CheckoutVerified: true})
		if errors.Is(err, ports.ErrLeaseConflict) {
			return nil // The promotion already released its own lease.
		}
		return err
	}
	releasePause, err := pool.AcquirePoolSetup(ctx, reg, lease, condition)
	if err != nil {
		if errors.Is(err, ports.ErrCommitUncertain) {
			release()
			err = errors.Join(err, finish())
		}
		return err
	}
	// Maintenance now owns the handoff, including deadlines admitted
	// during Git operations. Do not block new clients on checkout.
	startup.release()
	startup = nil
	defer releasePause()
	defer func() {
		release()
		if err != nil {
			err = errors.Join(err, finish())
		}
	}()

	// SingleBuilder may run slow Git checks while this setup holds the
	// worker lock. Cover that interval as well as worktree creation.
	defer w.pollWaiting(ctx)()
	// Fresh setup already bound its primary worktree. Only an existing
	// registration can need migration. Use the snapshot under worker.lock
	// before the lease, but bind only after the store accepts the condition.
	if condition != ports.PoolIfUnregistered {
		if _, err := r.deps.Repository.SingleBuilder(ctx, beforeLease); err != nil {
			return err
		}
	}
	w.identities, err = repo.PreparePool(setupCtx, reg)
	if err != nil {
		return err
	}
	release()
	for i := range model.PoolSize {
		if err := w.forSlot(i).verifyIdleCheckout(ctx); err != nil {
			return fmt.Errorf("verify %s before enabling the pool: %w", model.SlotID(i), err)
		}
	}
	return pool.EnablePool(ctx, reg, lease.Token, w.identities, condition)
}

// VerifyPoolSlot rechecks the local checkout and output path for diagnostics.
func (r *Runner) VerifyPoolSlot(ctx context.Context, reg model.Registration, index int) error {
	st, err := r.deps.OpenStore(reg.Repository.StateDir)
	if err != nil {
		return err
	}
	snap, err := st.Snapshot(ctx)
	if err != nil {
		return err
	}
	if snap.Registration != reg || index < 0 || index >= len(snap.Slots) {
		return fmt.Errorf("%w: pool registration changed", ports.ErrRegistrationConflict)
	}
	w := (&worker{r: r, reg: reg, identities: slotIdentities(snap)}).forSlot(index)
	builder := w.builder()
	// Diagnostics check lock identity without taking a flock that could
	// compete with a concurrently claimed slot.
	if err := checkoutlock.CheckIdentity(builder); err != nil {
		return err
	}
	probe := builder
	probe.MutationLock = ""
	if err := errors.Join(w.verifyCheckout(ctx, probe), w.checkSlotOutput(false)); err != nil {
		return err
	}
	// The diff may have run in a displaced checkout. Maintenance can
	// already own the lock, so inspect its identity without taking it.
	return errors.Join(worktreeid.VerifyLinked(builder), checkoutlock.CheckIdentity(builder))
}

func (w *worker) forSlot(index int) *worker {
	slot := *w
	slot.slot = index + 1
	return &slot
}

func (w *worker) builder() model.Builder {
	if w.slot != 0 {
		builder := w.reg.PoolBuilder(w.slot - 1)
		builder.Identity = w.identities[w.slot-1]
		return builder
	}
	return w.single
}

func slotIdentities(snap model.QueueSnapshot) (identities [model.PoolSize]model.WorktreeIdentity) {
	for i, slot := range snap.Slots {
		identities[i] = slot.Identity
	}
	return identities
}

func (w *worker) verifySlotBinding(ctx context.Context) error {
	builder := w.builder()
	if builder.MutationLock == "" {
		return nil
	}
	verify, ok := w.deps().Checkout.(ports.CheckoutIdentityVerifier)
	if !ok {
		return errors.New("the checkout port does not verify registered worktree identity")
	}
	ctx, release, err := checkoutlock.Acquire(ctx, builder)
	if err != nil {
		return err
	}
	defer release()
	return verify.VerifyIdentity(ctx, builder)
}

func (w *worker) jobRegistration() model.Registration {
	reg := w.reg
	reg.Builder = w.builder()
	return reg
}

func (w *worker) processSpec(job model.Job) ports.ProcessSpec {
	spec := jobSpec(w.jobRegistration(), job)
	spec.BuilderRoot = w.builder().Path
	spec.BuilderIdentity = w.builder().Identity.Root
	// A single builder becomes slot 1 when a second builder is added.
	spec.BazelOutputBase = w.reg.BazelOutputBase(max(0, w.slot-1))
	if w.slot != 0 {
		spec.BuilderSlot = model.SlotID(w.slot - 1)
		spec.SlotOutputDir = w.reg.SlotOutputDir(w.slot - 1)
	}
	return spec
}

func (w *worker) prepareSlotOutput() error {
	return w.checkSlotOutput(true)
}

func (w *worker) checkSlotOutput(create bool) error {
	if create {
		return cleanup.PrepareSlotOutput(w.reg, w.slot-1)
	}
	dir := w.reg.SlotOutputDir(w.slot - 1)
	// Diagnostics are read-only. An explicit clean may have removed a slot.
	for _, path := range []string{filepath.Dir(dir), dir} {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("slot output path %q must be a real directory", path)
		}
	}
	return nil
}

func verifySlotWorkingDirectory(spec ports.ProcessSpec) error {
	dir, err := filepath.EvalSymlinks(spec.Directory)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(spec.BuilderRoot, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("isolated job working directory %q leaves the builder worktree", spec.Directory)
	}
	return nil
}

func (w *worker) quarantine(ctx context.Context, token, id string, cause error) error {
	ctx, cancel := w.durable(ctx)
	defer cancel()
	diag := model.Diagnostic{
		Code:    "slot_unverified",
		Message: fmt.Sprintf("Builder %s could not be verified before staging: %v.", w.builder().Path, cause),
		Hint:    "Inspect this slot and run xq recover.",
	}
	safety := blocked(diag)
	safety.HoldPool = errors.Is(cause, checkoutlock.ErrUnverified)
	if safety.HoldPool {
		safety.BlockReason.Code = "checkout_activity_unverified"
	}
	release := func() (model.Job, error) {
		return w.store.(ports.PoolStore).QuarantineSlot(ctx, token, safety, w.now())
	}
	job, err := release()
	if errors.Is(err, ports.ErrCommitUncertain) {
		job, err = w.reconcileRelease(ctx, token, id, err, release)
	}
	if err == nil && job.Outcome != "" {
		w.unpin(ctx, job)
	}
	return err
}

type slotResult struct {
	index int
	err   error
}

// servePool dispatches in FIFO claim order and owns the worker lock until
// every slot goroutine has finalized or returned its durable recovery evidence.
func (w *worker) servePool(parent context.Context, n int) (err error) {
	if _, ok := w.store.(ports.PoolStore); !ok {
		return errors.New("the queue store does not support a builder pool")
	}
	ctx, cancel := context.WithCancel(parent)
	results := make(chan slotResult, n)
	busy := make([]bool, n)
	running := 0
	defer func() {
		cancel()
		if running != 0 {
			// The dispatch loop no longer polls while slots stop and restore.
			defer w.pollWaiting(parent)()
		}
		for ; running > 0; running-- {
			err = errors.Join(err, (<-results).err)
		}
	}()
	var idleSince time.Time
	for ctx.Err() == nil {
		recovering, err := recoveryRequested(w.stateDir)
		if err != nil {
			return err
		}
		if recovering && running == 0 {
			return nil
		}
		for i := range n {
			if busy[i] || recovering {
				continue
			}
			slot := w.forSlot(i)
			job, token, err := slot.claim(ctx)
			if err != nil {
				return err
			}
			if job != nil {
				busy[i], running = true, running+1
				go func() {
					_, err := slot.runJob(ctx, token, *job)
					if err != nil {
						cancel()
					}
					results <- slotResult{index: i, err: err}
				}()
			}
		}

		snap, err := w.store.Snapshot(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		if snap.Maintenance != nil {
			if _, err := w.recoverMaintenance(ctx, *snap.Maintenance); err != nil {
				return err
			}
		}
		switch {
		case running != 0 || needsWorker(snap):
			idleSince = time.Time{}
		case canLinger(snap):
			if idleSince.IsZero() {
				idleSince = w.now()
			} else if w.now().Sub(idleSince) >= w.opts().IdleTimeout {
				return nil
			}
		default:
			return nil
		}
		tick := time.NewTimer(w.opts().PollInterval)
		select {
		case <-ctx.Done():
		case res := <-results:
			busy[res.index], running = false, running-1
			if res.err != nil {
				tick.Stop()
				return res.err
			}
		case <-tick.C:
			if running == n || recovering {
				if err := w.expireWaiting(ctx); err != nil && ctx.Err() == nil {
					return err
				}
			}
		}
		tick.Stop()
	}
	return nil
}
