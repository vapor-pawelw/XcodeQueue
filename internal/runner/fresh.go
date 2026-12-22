package runner

import (
	"context"
	"errors"
	"fmt"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// ResumeFresh takes over a paused queue after an upgrade. A paused worker
// may still own the queue to supervise waiting deadlines. Ask it to yield
// exactly as for a snapshot upgrade, without signalling any process.
func (r *Runner) ResumeFresh(ctx context.Context, reg model.Registration, token string) (result error) {
	spawner, ok := r.deps.Spawner.(handoffSpawner)
	if !ok {
		return errors.New("a fresh resume requires worker handoff support")
	}
	dir := reg.Repository.StateDir
	st, err := r.deps.OpenStore(dir)
	if err != nil {
		return err
	}
	eligible := func() (model.QueueSnapshot, error) {
		snap, err := upgradeSnapshot(ctx, st, reg)
		if err != nil {
			return snap, err
		}
		if token != snap.DispatchToken() {
			return snap, fmt.Errorf("%w: the queue changed. Check xq status before resuming", ports.ErrInvalidTransition)
		}
		if !snap.PausedAndIdle() {
			return snap, fmt.Errorf("%w: use xq pause and wait for Ready to edit before resuming with --fresh-worker", ports.ErrInvalidTransition)
		}
		return snap, nil
	}
	startup, err := r.waitForStartup(ctx, dir)
	if err != nil {
		return err
	}
	requested := false
	defer func() {
		startup.release()
		if requested && result != nil {
			// Even a refusal can displace a timer. Maintenance can start
			// independently of worker.lock, and deadlines still apply to
			// that paused queue. Never take over an orphaned build here.
			result = errors.Join(result, r.activatePending(ctx, st, reg, func(s model.QueueSnapshot) bool {
				return !hasActiveLease(s) && needsWorker(s)
			}))
		}
	}()
	if _, err := eligible(); err != nil {
		return err
	}
	requested = true
	lock, owned, err := requestWorkerLock(ctx, dir, r.opts.LockRetry)
	if err != nil {
		return err
	}
	if !owned {
		return errors.New("worker did not yield the queue. Check xq status before retrying --fresh-worker")
	}
	defer lock.release()
	snap, err := eligible()
	if err != nil {
		return err
	}
	w := worker{r: r, store: st, stateDir: dir, reg: reg}
	defer w.pollWaiting(ctx)()
	resume := func(ctx context.Context) error {
		for i := range snap.BuilderSlots() {
			if err := r.deps.Repository.CheckIdleLock(ctx, snap, i); err != nil {
				return fmt.Errorf("cannot verify idle checkout for %s: %w", model.SlotID(i), err)
			}
		}
		return st.ResumeIdle(ctx, token)
	}
	if !hasWaitingWork(snap, true) {
		// Avoid starting an empty worker with the operator's environment.
		// Later admissions must acquire startup before activating.
		return resume(ctx)
	}
	return r.startWorker(ctx, spawner, reg, lock, startup, resume)
}
