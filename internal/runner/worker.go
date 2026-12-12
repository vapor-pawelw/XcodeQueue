package runner

import (
	"context"
	"errors"
	"fmt"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// worker owns the queue while its caller holds the worker lock.
type worker struct {
	r          *Runner
	store      ports.Store
	stateDir   string
	reg        model.Registration
	single     model.Builder // Runtime binding, kept out of registration equality.
	slot       int           // One-based in pool mode, zero for the single builder.
	identities [model.PoolSize]model.WorktreeIdentity
}

func (w *worker) opts() *Options          { return &w.r.opts }
func (w *worker) deps() *Deps             { return &w.r.deps }
func (w *worker) now() time.Time          { return w.r.opts.Now().UTC() }
func (w *worker) logf(f string, a ...any) { w.r.opts.Logf(f, a...) }

// durable returns a context for state writes and cleanup that must complete
// even after the job or worker context is cancelled.
func (w *worker) durable(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), w.opts().StoreTimeout)
}

// serve recovers orphaned state, then dispatches jobs until the worker should
// exit. It returns nil for an idle exit or shutdown. An error means queue
// state could not be read or updated, so nothing further is dispatched.
func (w *worker) serve(ctx context.Context, beforeDispatch func() error) error {
	if err := w.checkRegistration(ctx); err != nil {
		return err
	}
	if beforeDispatch != nil {
		if err := beforeDispatch(); err != nil {
			return err
		}
	}
	if err := w.recoverStale(ctx); err != nil {
		return err
	}
	// A retained pin can leave a long history of terminal refs to check.
	// New admissions see worker.lock held throughout this startup sweep.
	stopPolling := w.pollWaiting(ctx)
	w.sweepPins(ctx)
	stopPolling()
	if w.identities[0].Root.Inode != 0 {
		return w.servePool(ctx, model.PoolSize)
	}

	var idleSince, nextClaim time.Time
	for ctx.Err() == nil {
		if requested, err := recoveryRequested(w.stateDir); requested || err != nil {
			return err
		}
		if !w.now().Before(nextClaim) {
			job, token, err := w.claim(ctx)
			if err != nil {
				return err
			}
			if job != nil {
				idleSince = time.Time{}
				busy, err := w.runJob(ctx, token, *job)
				if err != nil {
					return err
				}
				if busy {
					nextClaim = w.now().Add(w.opts().RecheckInterval)
				}
				continue
			}
		} else if err := w.expireWaiting(ctx); err != nil && ctx.Err() == nil {
			return err
		}
		snap, err := w.store.Snapshot(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		if snap.Active != nil {
			return fmt.Errorf("job %s holds the builder lease while this worker owns the queue", snap.Active.JobID)
		}
		if snap.Maintenance != nil {
			if _, err := w.recoverMaintenance(ctx, *snap.Maintenance); err != nil {
				return err
			}
		}
		switch {
		case needsWorker(snap):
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
		wait := w.opts().PollInterval
		if d := nextClaim.Sub(w.now()); d > 0 && d < wait {
			wait = d
		}
		if sleep(ctx, wait) != nil {
			return nil
		}
	}
	return nil
}

// checkRegistration refuses to touch a builder unless durable state and the
// repository registration agree.
func (w *worker) checkRegistration(ctx context.Context) error {
	snap, err := w.store.Snapshot(ctx)
	if err != nil {
		return err
	}
	if w.reg != (model.Registration{}) && snap.Registration != w.reg {
		return fmt.Errorf("%w: queue state at %s differs from the requested registration", ports.ErrRegistrationConflict, w.stateDir)
	}
	read := w.deps().Repository.Registration
	if repo, ok := w.deps().Repository.(ports.PoolRepository); ok {
		// Read ownership separately from the live checkout. An interrupted
		// lease must still be reconciled if the worktree was exchanged.
		read = repo.ReadRegistration
	} else if len(snap.Slots) != 0 {
		return errors.New("the repository does not support a builder pool")
	}
	reg, err := read(ctx, snap.Registration.Repository)
	if err != nil {
		return fmt.Errorf("read builder registration: %w", err)
	}
	if reg != snap.Registration {
		return fmt.Errorf("%w: queue state at %s differs from the builder registration; inspect xq doctor",
			ports.ErrRegistrationConflict, w.stateDir)
	}
	if reg.Repository.StateDir != w.stateDir {
		return fmt.Errorf("%w: registration names state directory %s, not %s",
			ports.ErrRegistrationConflict, reg.Repository.StateDir, w.stateDir)
	}
	w.reg = reg
	if len(snap.Slots) == 0 {
		w.single, err = w.deps().Repository.SingleBuilder(ctx, snap)
		return err
	}
	w.identities = slotIdentities(snap)
	return nil
}

// claim takes the next job. An uncertain commit is resolved from a snapshot.
func (w *worker) claim(ctx context.Context) (*model.Job, string, error) {
	token := w.opts().NewToken()
	var res ports.ClaimResult
	var err error
	if w.slot == 0 {
		res, err = w.store.Claim(ctx, token, w.now())
	} else {
		res, err = w.store.(ports.PoolStore).ClaimSlot(ctx, w.slot-1, token, w.now())
	}
	if errors.Is(err, ports.ErrCommitUncertain) {
		snap, serr := w.store.Snapshot(ctx)
		if serr != nil {
			return nil, "", errors.Join(err, serr)
		}
		w.sweepPins(ctx)
		if a := snap.LeaseByToken(token); a != nil {
			job := findJob(snap, a.JobID)
			return job, token, nil
		}
		return nil, "", nil
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", nil
		}
		return nil, "", err
	}
	for _, j := range res.Expired {
		w.unpin(ctx, j)
	}
	return res.Job, token, nil
}

// pollWaiting keeps queue deadlines moving while the worker is occupied with
// a lease. Its lifetime includes cancellation cleanup and restoration.
func (w *worker) pollWaiting(ctx context.Context) func() {
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(w.opts().PollInterval)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				if err := w.expireWaiting(ctx); err != nil && ctx.Err() == nil {
					w.logf("expire waiting jobs: %v", err)
				}
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

func (w *worker) expireWaiting(ctx context.Context) error {
	pollCtx, cancel := context.WithTimeout(ctx, w.opts().StoreTimeout)
	defer cancel()
	expired, err := w.store.ExpireWaiting(pollCtx, w.now())
	if errors.Is(err, ports.ErrCommitUncertain) {
		// Read back terminal state before releasing any pins.
		sweepCtx, cancel := w.durable(ctx)
		defer cancel()
		w.sweepPins(sweepCtx)
		return nil
	}
	if err != nil {
		return err
	}
	for _, job := range expired {
		w.unpin(ctx, job)
	}
	return nil
}

// update journals evidence durably. UpdateActive is idempotent for the same
// update, so an uncertain commit is retried.
func (w *worker) update(ctx context.Context, token string, u ports.ActiveUpdate) error {
	ctx, cancel := w.durable(ctx)
	defer cancel()
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if err = w.store.UpdateActive(ctx, token, u); !errors.Is(err, ports.ErrCommitUncertain) {
			return err
		}
	}
	return err
}

// requeue returns a job that never touched the builder to its queue position.
func (w *worker) requeue(ctx context.Context, token, jobID string, diag model.Diagnostic) (model.Job, error) {
	ctx, cancel := w.durable(ctx)
	defer cancel()
	job, err := w.store.Requeue(ctx, token, diag, w.now())
	if errors.Is(err, ports.ErrCommitUncertain) {
		job, err = w.reconcileRelease(ctx, token, jobID, err, func() (model.Job, error) {
			return w.store.Requeue(ctx, token, diag, w.now())
		})
	}
	if err != nil {
		return model.Job{}, err
	}
	if job.Outcome != "" {
		w.unpin(ctx, job)
	}
	return job, nil
}

// finalize releases the lease with its safety result. Pins are released only
// when the checkout is verified.
func (w *worker) finalize(ctx context.Context, token, jobID string, c ports.Completion) (model.Job, error) {
	ctx, cancel := w.durable(ctx)
	defer cancel()
	job, err := w.store.Finalize(ctx, token, c)
	if errors.Is(err, ports.ErrCommitUncertain) {
		job, err = w.reconcileRelease(ctx, token, jobID, err, func() (model.Job, error) {
			return w.store.Finalize(ctx, token, c)
		})
	}
	if err != nil {
		return model.Job{}, err
	}
	if w.r.hooks.afterFinalize != nil {
		w.r.hooks.afterFinalize(job)
	}
	if c.Safety.CheckoutVerified {
		w.unpin(ctx, job)
	}
	return job, nil
}

// reconcileRelease resolves an uncertain lease release: if the lease is gone
// the release committed and the job is read back, otherwise it is retried.
func (w *worker) reconcileRelease(ctx context.Context, token, jobID string, cause error, retry func() (model.Job, error)) (model.Job, error) {
	snap, err := w.store.Snapshot(ctx)
	if err != nil {
		return model.Job{}, errors.Join(cause, err)
	}
	if a := snap.LeaseByToken(token); a != nil {
		return retry()
	}
	if job := findJob(snap, jobID); job != nil {
		return *job, nil
	}
	return model.Job{}, fmt.Errorf("%w; job %s is missing from queue state", cause, jobID)
}

func (w *worker) unpin(ctx context.Context, job model.Job) {
	ctx, cancel := w.durable(ctx)
	defer cancel()
	if err := w.deps().Repository.Unpin(ctx, w.reg.Repository, job.ID, job.Request.Source.Commit); err != nil {
		w.logf("release ref for %s: %v", job.ID, err)
	}
}
