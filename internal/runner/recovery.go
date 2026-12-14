package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"xcodequeue/internal/checkoutlock"
	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// Recovery may have nothing to reconcile or defer to a live worker. In
// either case, don't report success for a displaced single builder.
func (r *Runner) checkSingleRegistration(ctx context.Context, reg model.Registration) error {
	current, err := r.deps.Repository.Registration(ctx, reg.Repository)
	if err != nil {
		return fmt.Errorf("%w: %w", ports.ErrRecoveryUnsafe, err)
	}
	if current != reg {
		return ports.ErrRegistrationConflict
	}
	return nil
}

// recoverStale handles a lease left by a dead owner. The caller holds the
// worker lock, which proves that no other worker owns an active lease. A
// lease that cannot be verified becomes a builder block, which is not an
// error here; dispatch stays unavailable until Recover clears it.
func (w *worker) recoverStale(ctx context.Context) error {
	snap, err := w.store.Snapshot(ctx)
	if err != nil {
		return err
	}
	for i, slot := range snap.BuilderSlots() {
		if slot.Active == nil {
			continue
		}
		owner := w
		if len(snap.Slots) != 0 {
			owner = w.forSlot(i)
		}
		if _, err := owner.recoverActive(ctx, snap, *slot.Active); err != nil {
			return err
		}
	}
	if snap, err = w.store.Snapshot(ctx); err != nil {
		return err
	}
	if m := snap.Maintenance; m != nil {
		if _, err := w.recoverMaintenance(ctx, *m); err != nil {
			return err
		}
	}
	return nil
}

// recoverActive finalizes an orphaned job from its journal. It returns the
// safety result that was recorded.
func (w *worker) recoverActive(ctx context.Context, snap model.QueueSnapshot, lease model.ActiveLease) (ports.SafetyResult, error) {
	job := findJob(snap, lease.JobID)
	if job == nil {
		return ports.SafetyResult{}, fmt.Errorf("%w: active lease names unknown job %s", ports.ErrInvalidState, lease.JobID)
	}
	defer w.pollWaiting(ctx)()
	j := lease.Journal
	w.logf("recovering job %s left by a stopped worker", job.ID)
	if !j.StageStarted && !j.LaunchPending && j.Process == nil && job.StartedAt == nil &&
		checkoutlock.VerifyIdle(ctx, w.builder()) == nil && (w.slot != 0 || w.verifySlotBinding(ctx) == nil) {
		// Nothing touched the builder; keep the job's queue position.
		_, err := w.requeue(ctx, lease.Token, job.ID, model.Diagnostic{
			Code:    "worker_interrupted",
			Message: "The queue worker stopped before staging; the job keeps its place in the queue.",
		})
		return ports.SafetyResult{CheckoutVerified: true}, err
	}

	safety, activity := w.verifyLease(ctx, *job, j, nil)
	if activity == model.ActivityStopped && j.Process != nil && !j.ProcessStopped {
		next := j
		next.ProcessStopped = true
		if err := w.update(ctx, lease.Token, ports.ActiveUpdate{Journal: &next}); err != nil {
			w.logf("journal recovered process exit for %s: %v", job.ID, err)
		}
	}
	_, err := w.finalize(ctx, lease.Token, job.ID, ports.Completion{
		Outcome:    model.OutcomeFailed,
		FinishedAt: w.now(),
		Process:    model.ProcessResult{Activity: activity},
		Diagnostic: &model.Diagnostic{
			Code:    "worker_interrupted",
			Message: "The queue worker stopped while it held the builder; the command's result is unknown.",
			Hint:    "Resubmit the command.",
		},
		Safety: safety,
	})
	if err != nil {
		return ports.SafetyResult{}, fmt.Errorf("finalize recovered job %s: %w", job.ID, err)
	}
	return safety, nil
}

// verifyLease checks recorded process activity before the checkout. A
// process is inspected before anything else touches the builder, and the
// checkout is restored only after the process is verified stopped.
func (w *worker) verifyLease(ctx context.Context, job model.Job, j model.RecoveryJournal, recheck *ports.ToolRecheck) (ports.SafetyResult, model.ProcessActivity) {
	activity := model.ActivityStopped
	var inspectErr error
	switch {
	case j.ProcessStopped:
	case j.Process != nil:
		id := *j.Process
		spec := w.processSpec(job)
		if !j.LaunchPending && j.StageStarted && j.SavedCheckout != nil && job.ClientExitWithSurvivors() {
			spec.ClientExit = clientExit(job, recheck)
		}
		activity, inspectErr = w.deps().Process.Inspect(ctx, &id, spec)
	case j.LaunchPending:
		activity, inspectErr = w.deps().Process.Inspect(ctx, nil, w.processSpec(job))
	}
	if activity != model.ActivityStopped && activity != model.ActivityLive {
		activity = model.ActivityUnverified
	}
	if activity == model.ActivityStopped && inspectErr != nil {
		activity = model.ActivityUnverified
	}
	if activity != model.ActivityStopped {
		result := model.ProcessResult{Activity: activity}
		if inspectErr != nil {
			result.Diagnostic = &model.Diagnostic{Code: "process_inspection", Message: inspectErr.Error()}
		}
		return blocked(processDiag(job, j.Process, result)), activity
	}
	if err := checkoutlock.VerifyIdle(ctx, w.builder()); err != nil {
		return checkoutFailure(w.builder(), j.SavedCheckout, err), activity
	}
	if j.StageStarted {
		if j.SavedCheckout == nil {
			return blocked(model.Diagnostic{
				Code:    "restore_failed",
				Message: "Staging was recorded without the original checkout.",
				Hint:    "Inspect the builder and queue state with xq doctor.",
			}), activity
		}
		if err := w.restore(ctx, job, *j.SavedCheckout); err != nil {
			return checkoutFailure(w.builder(), j.SavedCheckout, err), activity
		}
	} else if w.builder().MutationLock != "" {
		if err := w.verifyIdleCheckout(ctx); err != nil {
			return checkoutFailure(w.builder(), nil, err), activity
		}
	}
	return ports.SafetyResult{CheckoutVerified: true}, activity
}

// recoverMaintenance releases a maintenance lease only when its owner is
// verified gone and the builder checkout passes preflight. A live owner is
// left alone. It reports whether the lease was released.
func (w *worker) recoverMaintenance(ctx context.Context, m model.MaintenanceLease) (bool, error) {
	gone, err := w.ownerGone(ctx, m.Owner)
	if err != nil || !gone {
		return false, nil
	}
	if err := w.verifySetupIdle(ctx, m); err != nil {
		return false, nil // A surviving or unverifiable Git owner still holds the queue.
	}
	w.logf("releasing maintenance lease of stopped process %d", m.Owner.PID)
	defer w.pollWaiting(ctx)()
	safety := ports.SafetyResult{CheckoutVerified: true}
	if err := w.verifyMaintenanceCheckouts(ctx); err != nil {
		safety = blocked(model.Diagnostic{
			Code:    "maintenance_interrupted",
			Message: fmt.Sprintf("A maintenance operation stopped and the builder at %s could not be verified: %v.", w.reg.Builder.Path, err),
			Hint:    "Inspect the builder checkout, then run xq recover.",
		})
	}
	dctx, cancel := w.durable(ctx)
	defer cancel()
	err = w.store.EndMaintenance(dctx, m.Token, safety)
	if errors.Is(err, ports.ErrCommitUncertain) || errors.Is(err, ports.ErrLeaseConflict) {
		snap, serr := w.store.Snapshot(dctx)
		if serr == nil && (snap.Maintenance == nil || snap.Maintenance.Token != m.Token) {
			return true, nil
		}
	}
	return err == nil, err
}

func (w *worker) verifySetupIdle(ctx context.Context, m model.MaintenanceLease) error {
	if m.PoolSetupLock.Inode == 0 {
		return nil
	}
	builder := w.reg.PoolBuilder(1)
	builder.Identity.Lock = m.PoolSetupLock
	return checkoutlock.VerifyIdle(ctx, builder)
}

func (w *worker) ownerGone(ctx context.Context, owner model.ProcessIdentity) (bool, error) {
	id, err := w.deps().Process.LookupIdentity(ctx, owner.PID)
	switch {
	case errors.Is(err, ports.ErrProcessMissing):
		return true, nil
	case err != nil:
		return false, err
	default:
		return id.StartID != owner.StartID, nil
	}
}

// verifyIdleCheckout verifies a builder that no job holds: Git state is
// readable, no operation is in progress and no tracked change exists.
func (w *worker) verifyIdleCheckout(ctx context.Context) error {
	builder := w.builder()
	if err := checkoutlock.VerifyIdle(ctx, builder); err != nil {
		return err
	}
	if err := w.verifyCheckout(ctx, builder); err != nil {
		return err
	}
	// Preflight can spend time reading a diff after checking identity.
	// Reacquire the registered lock and verify the checkout before clearing
	// the block and releasing its pin.
	return w.verifySlotBinding(ctx)
}

func (w *worker) verifyCheckout(ctx context.Context, builder model.Builder) error {
	head, err := w.deps().BuilderHead(ctx, builder)
	if err != nil {
		return err
	}
	_, err = w.deps().Checkout.Preflight(ctx, builder, head)
	return err
}

type recheckTarget struct {
	jobID, token  string
	bazelLocation ports.BazelLocation
}

func (t recheckTarget) slot(s model.QueueSnapshot) (int, error) {
	if j := findJob(s, t.jobID); j != nil && t.token != "" {
		if i, token := s.JobRecheck(*j); token == t.token {
			return i, nil
		}
	}
	return -1, fmt.Errorf("%w: this job no longer matches an eligible process block. Check xq status", ports.ErrRecoveryUnsafe)
}

// Called with worker.lock held. Never enter general recovery on a stale
// request. Registration and restore use the same checks as operator recovery.
func (w *worker) recheckBlock(ctx context.Context, target recheckTarget) error {
	snap, err := w.store.Snapshot(ctx)
	if err != nil {
		return err
	}
	i, err := target.slot(snap)
	if err != nil {
		return err
	}
	timer := *w
	defer timer.pollWaiting(ctx)()
	if err := w.checkRegistration(ctx); err != nil {
		return err
	}
	owner := w
	if len(snap.Slots) != 0 {
		owner = w.forSlot(i)
	}
	return owner.verifyAndClearBlock(ctx, snap, snap.BuilderSlots()[i].Block, &target)
}

// recoverBlock clears a builder block after verifying its evidence again.
func (w *worker) recoverBlock(ctx context.Context, snap model.QueueSnapshot) error {
	defer w.pollWaiting(ctx)()
	var result error
	for i, slot := range snap.BuilderSlots() {
		if slot.Block == nil {
			continue
		}
		owner := w
		if len(snap.Slots) != 0 {
			owner = w.forSlot(i)
		}
		result = errors.Join(result, owner.verifyAndClearBlock(ctx, snap, slot.Block, nil))
	}
	return result
}

func (w *worker) verifyMaintenanceCheckouts(ctx context.Context) error {
	snap, err := w.store.Snapshot(ctx)
	if err != nil {
		return err
	}
	if len(snap.Slots) == 0 {
		return w.verifyIdleCheckout(ctx)
	}
	var result error
	for i := range snap.Slots {
		result = errors.Join(result, w.forSlot(i).verifyIdleCheckout(ctx))
	}
	return result
}

func (w *worker) verifyAndClearBlock(ctx context.Context, snap model.QueueSnapshot, b *model.BuilderBlock, target *recheckTarget) error {
	var job *model.Job
	var recheck *ports.ToolRecheck
	activity := model.ActivityStopped
	safety := ports.SafetyResult{CheckoutVerified: true}
	switch {
	case b.Active != nil:
		if job = findJob(snap, b.Active.JobID); job == nil {
			return fmt.Errorf("%w: the builder block names unknown job %s", ports.ErrRecoveryUnsafe, b.Active.JobID)
		}
		if target != nil {
			recheck = &ports.ToolRecheck{BazelLocation: target.bazelLocation}
			defer func() {
				if recheck.StartupLock != nil {
					_ = recheck.StartupLock.Close()
				}
			}()
		}
		safety, activity = w.verifyLease(ctx, *job, b.Active.Journal, recheck)
	case w.slot != 0 && (b.Diagnostic.Code == "slot_unverified" || b.Diagnostic.Code == "checkout_activity_unverified" ||
		b.Diagnostic.Code == "checkout_unverified"):
		if err := w.verifyIdleCheckout(ctx); err != nil {
			safety = checkoutFailure(w.builder(), nil, err)
		} else if err := w.prepareSlotOutput(); err != nil {
			safety = blocked(model.Diagnostic{Code: "slot_unverified", Message: err.Error()})
		}
	case b.Maintenance != nil:
		gone, err := w.ownerGone(ctx, b.Maintenance.Owner)
		switch {
		case err != nil:
			safety = blocked(model.Diagnostic{Code: "maintenance_unverified", Message: err.Error()})
		case !gone:
			safety = blocked(model.Diagnostic{
				Code:    "maintenance_live",
				Message: fmt.Sprintf("Maintenance process %d is still running.", b.Maintenance.Owner.PID),
			})
		default:
			if err := errors.Join(w.verifySetupIdle(ctx, *b.Maintenance), w.verifyMaintenanceCheckouts(ctx)); err != nil {
				safety = blocked(model.Diagnostic{Code: "checkout_unverified", Message: err.Error()})
			}
		}
	default:
		safety = blocked(model.Diagnostic{Code: "block_unexplained", Message: "The builder block has no recorded lease evidence."})
	}
	if !safety.CheckoutVerified {
		d := safety.BlockReason
		if target != nil && job != nil {
			// A refused agent request must not recommend broader recovery,
			// signalling a daemon or changing the checkout.
			ref := model.JobReference(job.Sequence)
			msg := d.Message
			if activity == model.ActivityLive {
				msg = fmt.Sprintf("A process from %s is still running and XQ could not verify it is idle.", ref)
				if recheck != nil && recheck.ProbeFailure != nil {
					msg += " " + recheck.ProbeFailure.Error() + "."
				}
			}
			refusal := fmt.Errorf("%w: %s Leave the checkout untouched and inspect xq status %s.", ports.ErrRecoveryUnsafe, msg, ref)
			if recheck != nil && recheck.ProbeFailure != nil {
				return &ports.BazelRefusal{Code: recheck.ProbeFailure.Code, Err: refusal}
			}
			return refusal
		}
		if b.Shared && b.Diagnostic.Code == "checkout_activity_unverified" && !safety.HoldPool &&
			activity == model.ActivityStopped && (job == nil || job.Request.Isolated) {
			dctx, cancel := w.durable(ctx)
			defer cancel()
			if err := w.store.(ports.PoolStore).LocalizeCheckoutBlock(dctx, b.Token, *d); err != nil {
				return err
			}
		}
		msg := d.Message
		if d.Hint != "" {
			msg += " " + d.Hint
		}
		return fmt.Errorf("%w: %s", ports.ErrRecoveryUnsafe, msg)
	}

	// Clear only the block that was verified.
	dctx, cancel := w.durable(ctx)
	defer cancel()
	err := w.store.ClearBlock(dctx, b.Token)
	if errors.Is(err, ports.ErrCommitUncertain) {
		if after, serr := w.store.Snapshot(dctx); serr == nil {
			stillBlocked := false
			for _, slot := range after.BuilderSlots() {
				stillBlocked = stillBlocked || (slot.Block != nil && slot.Block.Token == b.Token)
			}
			if !stillBlocked {
				err = nil
			}
		}
	}
	if err != nil {
		return err
	}
	w.logf("cleared builder block %s", b.Diagnostic.Code)
	if job != nil && job.Outcome != "" {
		w.unpin(ctx, *job)
	}
	return nil
}

// gitHead reads the builder's checked-out commit without inheriting a
// caller's Git environment.
func gitHead(ctx context.Context, builder model.Builder) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", builder.Path, "rev-parse", "--verify", "--end-of-options", "HEAD^{commit}")
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("read builder HEAD: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}
