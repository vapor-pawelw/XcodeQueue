package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// EnablePool provisions a second worktree under a maintenance lease. The
// on-disk registration identity stays unchanged throughout the upgrade.
func (r *Runner) EnablePool(ctx context.Context, reg model.Registration) (err error) {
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
	snap, err := st.Snapshot(ctx)
	if err != nil || len(snap.Slots) != 0 {
		return err
	}
	owner, err := r.deps.Process.LookupIdentity(ctx, os.Getpid())
	if err != nil {
		return fmt.Errorf("identify builder pool setup process: %w", err)
	}
	lease := model.MaintenanceLease{Token: r.opts.NewToken(), Owner: owner}
	w := worker{r: r, store: st, stateDir: reg.Repository.StateDir, reg: reg}
	release := func() error {
		dctx, cancel := w.durable(ctx)
		defer cancel()
		err := st.EndMaintenance(dctx, lease.Token, ports.SafetyResult{CheckoutVerified: true})
		if errors.Is(err, ports.ErrLeaseConflict) {
			return nil // The upgrade already released its own lease.
		}
		return err
	}
	if err := pool.AcquirePoolSetup(ctx, lease); err != nil {
		if errors.Is(err, ports.ErrCommitUncertain) {
			err = errors.Join(err, release())
		}
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, release())
		}
		dctx, cancel := w.durable(ctx)
		defer cancel()
		if current, readErr := st.Snapshot(dctx); readErr == nil && len(current.Slots) != 0 {
			if held, err := lockHeld(reg.Repository.StateDir); err == nil && held {
				r.handoffPool(ctx, reg)
			} else {
				r.activateIfNeeded(ctx, st, reg)
			}
		} else {
			r.activateIfNeeded(ctx, st, reg)
		}
	}()

	if err = repo.PreparePool(ctx, reg); err != nil {
		return err
	}
	for i := range model.PoolSize {
		slot := w.forSlot(i)
		if err := slot.verifyIdleCheckout(ctx); err != nil {
			return fmt.Errorf("verify %s before enabling the pool: %w", model.SlotID(i), err)
		}
	}
	return pool.EnablePool(ctx, reg, lease.Token)
}

// A worker from an older binary cannot read pool state or do its ordinary
// restart handshake. Launch a replacement even if that worker still holds
// the lock. A compatible owner can continue under the same lock.
func (r *Runner) handoffPool(ctx context.Context, reg model.Registration) {
	if r.deps.Spawner == nil {
		return
	}
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.opts.ActivateTimeout)
	defer cancel()
	if _, err := r.deps.Spawner.Spawn(dctx, reg); err != nil {
		r.opts.Logf("start pool worker after upgrade: %v; run xq resume to retry", err)
	}
}

// VerifyPoolSlot rechecks the local checkout and output path for diagnostics.
func (r *Runner) VerifyPoolSlot(ctx context.Context, reg model.Registration, index int) error {
	w := (&worker{r: r, reg: reg}).forSlot(index)
	// Status and doctor must not contend with staging for the mutation lock.
	builder := w.builder()
	builder.MutationLock = ""
	return errors.Join(w.verifyCheckout(ctx, builder), w.checkSlotOutput(false))
}

func (w *worker) forSlot(index int) *worker {
	slot := *w
	slot.slot = index + 1
	return &slot
}

func (w *worker) builder() model.Builder {
	if w.slot != 0 {
		return w.reg.PoolBuilder(w.slot - 1)
	}
	return w.reg.Builder
}

func (w *worker) jobRegistration() model.Registration {
	reg := w.reg
	reg.Builder = w.builder()
	return reg
}

func (w *worker) processSpec(job model.Job) ports.ProcessSpec {
	spec := jobSpec(w.jobRegistration(), job)
	if w.slot != 0 {
		spec.BuilderRoot = w.builder().Path
		spec.BuilderSlot = model.SlotID(w.slot - 1)
		spec.SlotOutputDir = w.reg.SlotOutputDir(w.slot - 1)
	}
	return spec
}

func (w *worker) prepareSlotOutput() error {
	return w.checkSlotOutput(true)
}

func (w *worker) checkSlotOutput(create bool) error {
	dir := w.reg.SlotOutputDir(w.slot - 1)
	// Cleanup may have removed the slot's directory. Create one level at a
	// time and refuse symlinks so misconfigured slots cannot share outputs.
	for _, path := range []string{filepath.Dir(dir), dir} {
		if create {
			if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
		}
		info, err := os.Lstat(path)
		if !create && errors.Is(err, os.ErrNotExist) {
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
	release := func() (model.Job, error) {
		return w.store.(ports.PoolStore).QuarantineSlot(ctx, token, diag, w.now())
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
func (w *worker) servePool(parent context.Context, initial model.QueueSnapshot) (err error) {
	if _, ok := w.store.(ports.PoolStore); !ok {
		return errors.New("the queue store does not support a builder pool")
	}
	ctx, cancel := context.WithCancel(parent)
	n := len(initial.Slots)
	results := make(chan slotResult, n)
	busy := make([]bool, n)
	running := 0
	defer func() {
		cancel()
		for ; running > 0; running-- {
			err = errors.Join(err, (<-results).err)
		}
	}()
	var idleSince time.Time
	for ctx.Err() == nil {
		for i := range n {
			if busy[i] {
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
			if running == n {
				if err := w.expireWaiting(ctx); err != nil && ctx.Err() == nil {
					return err
				}
			}
		}
		tick.Stop()
	}
	return nil
}
