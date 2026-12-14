package runner

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"xcodequeue/internal/checkoutlock"
	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// outputRecordInterval bounds state writes for the last output time.
const outputRecordInterval = time.Second

var (
	errJobCancelled   = errors.New("job cancellation was requested")
	errWorkerStopping = errors.New("the queue worker is stopping")
	errLeaseLost      = errors.New("the builder lease no longer belongs to this job")
	errDispatchHeld   = errors.New("pool dispatch is held for recovery")
)

// run is one claimed job under its builder lease.
type run struct {
	w       *worker
	token   string
	job     model.Job
	journal model.RecoveryJournal
	ctx     context.Context // Cancelled by persisted cancellation or worker shutdown.
	cancel  context.CancelCauseFunc

	checkoutTime time.Duration
	assetsTime   time.Duration
	restoreTime  time.Duration
}

// end describes how a job finishes after it may have touched the builder.
type end struct {
	outcome        model.JobOutcome
	diag           *model.Diagnostic
	assets         []model.AssetDiagnostic
	process        model.ProcessResult
	staged         bool // Staging was attempted, so the checkout must be restored.
	retainCheckout bool // Verification detected unexpected state. Leave it for recovery.
}

// runJob executes a claimed job. busy reports a requeue that should wait for
// the recheck interval. An error means state could not be updated, so the
// worker must stop dispatching; any lease left behind is recovered later.
func (w *worker) runJob(parent context.Context, token string, job model.Job) (busy bool, err error) {
	if w.slot == 0 {
		defer w.pollWaiting(parent)()
	}
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(parent))
	stopParent := context.AfterFunc(parent, func() { cancel(errWorkerStopping) })
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		w.watchCancellation(ctx, cancel, token, job.ID)
	}()
	defer func() {
		stopParent()
		cancel(nil)
		<-watchDone
	}()

	r := &run{w: w, token: token, job: job, ctx: ctx, cancel: cancel}
	return r.execute()
}

// watchCancellation polls durable state for a cancellation request.
func (w *worker) watchCancellation(ctx context.Context, cancel context.CancelCauseFunc, token, jobID string) {
	tick := time.NewTicker(w.opts().CancelPollInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		snap, err := w.store.Snapshot(ctx)
		if err != nil {
			continue // Transient; the lease is still ours.
		}
		if snap.LeaseByToken(token) == nil {
			cancel(errLeaseLost)
			return
		}
		if job := findJob(snap, jobID); job != nil && job.CancelRequestedAt != nil {
			cancel(errJobCancelled)
			return
		}
	}
}

func (r *run) checkpoint(ctx context.Context, cp Checkpoint) {
	if f := r.w.opts().Checkpoint; f != nil {
		f(ctx, r.job.ID, cp)
	}
}

func (r *run) stopped() bool { return r.ctx.Err() != nil }

// cancelled re-reads durable state before a builder mutation or launch, so a
// cancellation recorded before that point is honored without waiting for the
// poller. A cancellation arriving later is handled as an in-flight stop.
func (r *run) cancelled() bool {
	if r.stopped() {
		return true
	}
	snap, err := r.w.store.Snapshot(r.ctx)
	if err != nil {
		return r.stopped()
	}
	if snap.LeaseByToken(r.token) == nil {
		r.cancel(errLeaseLost)
	} else if job := findJob(snap, r.job.ID); job != nil && job.CancelRequestedAt != nil {
		r.cancel(errJobCancelled)
	} else if snap.DispatchHeld() {
		r.cancel(errDispatchHeld)
	}
	return r.stopped()
}

func (r *run) builder() model.Builder { return r.w.builder() }

func (r *run) commit() string { return r.job.Request.Source.Commit }

func (r *run) execute() (bool, error) {
	w := r.w
	r.checkpoint(r.ctx, CheckpointClaimed)
	if r.stopped() {
		return false, r.cancelBeforeStaging(nil)
	}
	if w.slot != 0 {
		if err := w.prepareSlotOutput(); err != nil {
			if r.cancelled() {
				return false, r.cancelBeforeStaging(err)
			}
			return false, w.quarantine(r.ctx, r.token, r.job.ID, err)
		}
	}
	started := time.Now()
	snapshot, err := w.snapshotCheckout(r.job)
	var saved model.SavedCheckout
	if err == nil {
		if snapshot != nil {
			saved, err = snapshot.PreflightSnapshot(r.ctx, r.builder(), r.job.Request.Source)
		} else {
			saved, err = w.deps().Checkout.Preflight(r.ctx, r.builder(), r.commit())
		}
	}
	r.checkoutTime = time.Since(started)
	if w.slot == 0 && completedLockFailure(err) {
		// Keep the failed preflight as evidence even if cancellation won
		// and the lock has since become available.
		return false, r.blockSingleCheckout(err)
	}
	if r.cancelled() {
		return false, r.cancelBeforeStaging(err)
	}
	if err != nil {
		if errors.Is(err, ports.ErrSnapshotSourceBuilder) {
			return false, r.finish(end{outcome: model.OutcomeFailed, diag: &model.Diagnostic{
				Code: "snapshot_source_is_builder", Message: err.Error(),
			}})
		}
		diag := model.Diagnostic{
			Code: "builder_busy",
			Message: fmt.Sprintf("The builder at %s has changes that prevent staging: %v.",
				r.builder().Path, err),
			Hint: fmt.Sprintf("Commit, stash or move the changes in the builder. The queue rechecks every %s.",
				w.opts().RecheckInterval),
		}
		if !errors.Is(err, ports.ErrBuilderBusy) {
			diag.Code = "builder_unavailable"
			diag.Message = fmt.Sprintf("The builder at %s could not be verified before staging: %v.", r.builder().Path, err)
			diag.Hint = fmt.Sprintf("Run xq doctor and fix the builder checkout. The queue rechecks every %s.",
				w.opts().RecheckInterval)
		}
		if w.slot == 0 {
			return true, r.requeue(diag)
		}
		if errors.Is(err, checkoutlock.ErrUnverified) {
			return false, w.quarantine(r.ctx, r.token, r.job.ID, err)
		}
		slotErr := w.verifyIdleCheckout(r.ctx)
		if r.cancelled() {
			return false, r.cancelBeforeStaging(slotErr)
		}
		if slotErr != nil {
			return false, w.quarantine(r.ctx, r.token, r.job.ID, slotErr)
		}
		return false, r.finish(end{outcome: model.OutcomeFailed, diag: &diag})
	}

	r.journal = model.RecoveryJournal{SavedCheckout: &saved, StageStarted: true}
	if err := r.record(ports.ActiveUpdate{}); err != nil {
		// The intent may not be durable, so staging must not start. A
		// requeue is refused if the intent did commit; restore instead.
		if rerr := r.requeue(model.Diagnostic{Code: "state_write_failed", Message: err.Error()}); rerr == nil {
			return false, nil
		}
		return false, r.finish(end{outcome: model.OutcomeFailed, staged: true, diag: stateDiag(err)})
	}
	// Staging is not interrupted part way; cancellation is honored after it.
	started = time.Now()
	stageCtx := context.WithoutCancel(r.ctx)
	if snapshot != nil {
		err = snapshot.StageSnapshot(stageCtx, r.builder(), r.job.Request.Source, saved)
	} else {
		err = w.deps().Checkout.Stage(stageCtx, r.builder(), r.commit(), saved)
	}
	r.checkoutTime += time.Since(started)
	if err != nil {
		return false, r.finish(end{outcome: model.OutcomeFailed, staged: true, diag: &model.Diagnostic{
			Code:    "stage_failed",
			Message: fmt.Sprintf("Could not check out %s in the builder: %v.", r.commit(), err),
		}})
	}
	_ = r.record(ports.ActiveUpdate{Phase: model.PhaseCheckingAssets})
	r.checkpoint(r.ctx, CheckpointStaged)
	if r.cancelled() {
		return false, r.finish(r.cancelEnd())
	}

	if err := w.verifySlotBinding(r.ctx); err != nil {
		return false, r.finish(slotBindingFailed(err))
	}
	var payloads map[string]model.LFSPayload
	if snapshot != nil {
		payloads = make(map[string]model.LFSPayload)
	}
	started = time.Now()
	e, ok := r.materialize(payloads)
	r.assetsTime = time.Since(started)
	if !ok {
		return false, r.finish(e)
	}
	r.checkpoint(r.ctx, CheckpointLaunch)
	if r.cancelled() {
		return false, r.finish(r.cancelEnd())
	}
	if snapshot != nil {
		started = time.Now()
		err := snapshot.VerifySnapshot(r.ctx, r.builder(), r.commit(), payloads)
		r.checkoutTime += time.Since(started)
		if r.cancelled() {
			return false, r.finish(r.cancelEnd())
		}
		if err != nil {
			if errors.Is(err, checkoutlock.ErrUnverified) {
				return false, r.finish(slotBindingFailed(err))
			}
			return false, r.finish(end{outcome: model.OutcomeFailed, staged: true, retainCheckout: true, diag: &model.Diagnostic{
				Code: "snapshot_verification_failed", Message: err.Error(),
				Hint: "Inspect the builder changes, then run xq recover when the checkout is safe.",
			}})
		}
	}
	return false, r.finish(r.launch())
}

func (r *run) materialize(payloads map[string]model.LFSPayload) (end, bool) {
	w := r.w
	var paths []string
	if f := w.opts().RequiredPaths; f != nil {
		var err error
		if paths, err = f(r.ctx, w.jobRegistration(), r.job); err != nil {
			if r.stopped() {
				return r.cancelEnd(), false
			}
			detail := err.Error()
			return r.assetFailure(end{outcome: model.OutcomeFailed, staged: true, diag: &model.Diagnostic{
				Code:    "asset_config_invalid",
				Message: fmt.Sprintf("Could not read the required LFS path configuration: %s.", detail),
			}}, detail), false
		}
	}
	diags, err := w.deps().Assets.Materialize(r.ctx, ports.AssetRequest{
		Registration: w.jobRegistration(), Commit: r.commit(), RequiredPaths: paths, Materialized: payloads,
	})
	if err == nil {
		return end{}, true
	}
	detail := err.Error()
	e := end{outcome: model.OutcomeFailed, staged: true}
	switch {
	case r.stopped():
		e = r.cancelEnd()
	case errors.Is(err, ports.ErrAssetsMissing):
		e.diag = &model.Diagnostic{
			Code:    "assets_missing",
			Message: "Required LFS objects are missing from the local cache, so the command was not launched.",
			Hint:    "Fetch the listed objects with git lfs fetch, then resubmit the job.",
		}
	default:
		e.diag = &model.Diagnostic{
			Code:    "asset_check_failed",
			Message: fmt.Sprintf("The LFS asset check failed, so the command was not launched: %s.", detail),
		}
	}
	e.assets = diags
	return r.assetFailure(e, detail), false
}

func (r *run) launch() end {
	w := r.w
	if err := w.verifySlotBinding(r.ctx); err != nil {
		return slotBindingFailed(err)
	}
	spec := r.spec()
	if r.job.Request.Isolated {
		if err := verifySlotWorkingDirectory(spec); err != nil {
			return end{outcome: model.OutcomeFailed, staged: true, diag: &model.Diagnostic{
				Code: "isolated_working_directory", Message: err.Error(),
			}}
		}
	}
	r.journal.LaunchPending = true
	if err := r.record(ports.ActiveUpdate{Phase: model.PhaseRunning}); err != nil {
		return end{outcome: model.OutcomeFailed, staged: true, diag: stateDiag(err),
			process: model.ProcessResult{Activity: model.ActivityStopped}}
	}
	if r.cancelled() {
		e := r.cancelEnd()
		e.process.Activity = model.ActivityStopped
		return e
	}
	// Recording launch intent and reading cancellation can wait on the
	// state lock. Recheck ownership after that wait, just before Start.
	if err := w.verifySlotBinding(r.ctx); err != nil {
		e := slotBindingFailed(err)
		e.process.Activity = model.ActivityStopped
		return e
	}
	res, err := w.deps().Process.Start(r.ctx, spec)
	h := res.Handle
	if h == nil {
		activity := res.Activity
		if activity != model.ActivityStopped {
			activity = model.ActivityUnverified
		}
		e := end{outcome: model.OutcomeFailed, staged: true, process: model.ProcessResult{Activity: activity},
			diag: &model.Diagnostic{
				Code:    "launch_failed",
				Message: fmt.Sprintf("Could not launch %q: %v.", spec.Argv[0], err),
			}}
		if r.stopped() && activity == model.ActivityStopped {
			e = r.cancelEnd()
			e.process.Activity = activity
		}
		return e
	}
	if err != nil {
		w.logf("job %s: launch reported %v; supervising the started process", r.job.ID, err)
	}

	id, started := h.Identity(), h.StartedAt()
	r.journal.Process, r.journal.LaunchPending = &id, false
	if err := r.record(ports.ActiveUpdate{StartedAt: &started}); err != nil {
		w.logf("job %s: journal process identity: %v; stopping it", r.job.ID, err)
		h.RequestStop()
	}
	result, werr := r.supervise(h)

	stopped := result.Activity == model.ActivityStopped
	if stopped {
		r.journal.ProcessStopped = true
		if err := r.record(ports.ActiveUpdate{ExitedAt: result.ExitedAt, LastOutputAt: result.LastOutputAt}); err != nil {
			w.logf("job %s: journal process exit: %v", r.job.ID, err)
		}
	}
	e := end{process: result, staged: true}
	switch {
	case result.StopReason == model.StopTimedOut:
		e.outcome = model.OutcomeTimedOut
	case result.StopReason == model.StopRequested:
		e.outcome = model.OutcomeCancelled
		if errors.Is(context.Cause(r.ctx), errWorkerStopping) {
			e.diag = &model.Diagnostic{Code: "worker_stopped", Message: "The queue worker stopped while the job was running."}
		}
	case result.ExitCode != nil && *result.ExitCode == 0 && werr == nil:
		e.outcome = model.OutcomeSucceeded
	default:
		e.outcome = model.OutcomeFailed
	}
	if werr != nil && result.Diagnostic == nil {
		e.diag = &model.Diagnostic{Code: "process_supervision_failed", Message: werr.Error()}
	}
	return e
}

// supervise waits for the child, forwarding cancellation and output times.
func (r *run) supervise(h ports.ProcessHandle) (model.ProcessResult, error) {
	tick := time.NewTicker(r.w.opts().CancelPollInterval)
	defer tick.Stop()
	cancelled := r.ctx.Done()
	stopping := h.Stopping()
	var lastOutput, lastWrite time.Time
	for {
		select {
		case <-h.Done():
			return h.Wait()
		case <-cancelled:
			cancelled = nil
			h.RequestStop()
		case <-stopping:
			stopping = nil
			_ = r.record(ports.ActiveUpdate{Phase: model.PhaseStopping})
		case <-tick.C:
			// Each record is a synced state write, so output times are
			// recorded at most once per outputRecordInterval.
			if t := h.LastOutputAt(); t != nil && t.After(lastOutput) && time.Since(lastWrite) >= outputRecordInterval {
				lastOutput, lastWrite = *t, time.Now()
				_ = r.record(ports.ActiveUpdate{LastOutputAt: t})
			}
		}
	}
}

// finish restores the checkout when that is safe and releases the lease.
func (r *run) finish(e end) error {
	w := r.w
	safety := ports.SafetyResult{CheckoutVerified: true}
	switch {
	case e.process.Activity == model.ActivityLive || e.process.Activity == model.ActivityUnverified:
		safety = blocked(processDiag(r.job, r.journal.Process, e.process))
	case e.retainCheckout:
		safety = blocked(*e.diag)
	case e.staged:
		_ = r.record(ports.ActiveUpdate{Phase: model.PhaseRestoring})
		started := time.Now()
		err := w.restore(r.ctx, r.job, *r.journal.SavedCheckout)
		r.restoreTime = time.Since(started)
		if err != nil {
			safety = checkoutFailure(r.builder(), r.journal.SavedCheckout, err)
		}
	}
	if e.outcome == "" {
		e.outcome = model.OutcomeFailed
	}
	// Publish before finalization so a waiting client can read the sample as
	// soon as it sees a terminal job. Zero means the phase wasn't measured.
	w.logf("xq_phase_timing_v1 job=%s admitted_at=%s checkout_ns=%d assets_ns=%d restore_ns=%d",
		model.JobReference(r.job.Sequence), r.job.AdmittedAt.UTC().Format(time.RFC3339Nano),
		r.checkoutTime.Nanoseconds(), r.assetsTime.Nanoseconds(), r.restoreTime.Nanoseconds())
	job, err := w.finalize(r.ctx, r.token, r.job.ID, ports.Completion{
		Outcome:          e.outcome,
		FinishedAt:       w.now(),
		Process:          e.process,
		Diagnostic:       e.diag,
		AssetDiagnostics: e.assets,
		Safety:           safety,
	})
	if err != nil {
		return fmt.Errorf("finalize job %s: %w", r.job.ID, err)
	}
	if !safety.CheckoutVerified {
		w.logf("job %s finished %s; builder blocked: %s", job.ID, job.Outcome, safety.BlockReason.Message)
	}
	return nil
}

// restore runs with a fresh, bounded context so cancellation cannot
// interrupt it.
func (w *worker) restore(ctx context.Context, job model.Job, saved model.SavedCheckout) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), w.opts().RestoreTimeout)
	defer cancel()
	if f := w.opts().Checkpoint; f != nil {
		f(ctx, job.ID, CheckpointRestore)
	}
	builder := w.builder()
	snapshot, err := w.snapshotCheckout(job)
	if err != nil {
		return err
	}
	if snapshot != nil {
		err = snapshot.RestoreSnapshot(ctx, builder, job.Request.Source.Commit, saved)
	} else {
		err = w.deps().Checkout.Restore(ctx, builder, job.Request.Source.Commit, saved)
	}
	if err != nil {
		return err
	}
	return checkoutlock.VerifyIdle(ctx, builder)
}

func (w *worker) snapshotCheckout(job model.Job) (ports.SnapshotCheckout, error) {
	if job.Request.SourceMode != model.SourceSnapshot {
		return nil, nil
	}
	checkout, supported := w.deps().Checkout.(ports.SnapshotCheckout)
	if !supported {
		return nil, errors.New("builder checkout does not support verified snapshots")
	}
	return checkout, nil
}

func (r *run) blockSingleCheckout(err error) error {
	return r.finish(end{outcome: model.OutcomeFailed, retainCheckout: true,
		diag: checkoutFailure(r.builder(), nil, err).BlockReason})
}

func (r *run) requeue(diag model.Diagnostic) error {
	// Cancellation can also precede preflight entirely. Never publish a
	// verified single builder while Git may still be mutating it.
	if r.w.slot == 0 && r.builder().MutationLock != "" {
		if err := r.recheckCheckoutLock(); err != nil {
			return r.blockSingleCheckout(err)
		}
	}
	if _, err := r.w.requeue(r.ctx, r.token, r.job.ID, diag); err != nil {
		return fmt.Errorf("requeue job %s: %w", r.job.ID, err)
	}
	return nil
}

// A cancelled lock wait says nothing about whether the owner has exited.
// Only an independent failure must survive a later successful probe.
func completedLockFailure(err error) bool {
	return errors.Is(err, checkoutlock.ErrUnverified) &&
		!errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

func (r *run) recheckCheckoutLock() error {
	ctx, cancel := r.w.durable(r.ctx)
	defer cancel()
	return checkoutlock.VerifyIdle(ctx, r.builder())
}

// Requeue marks a slot verified. Cancellation can interrupt either preflight
// lock check while Git is still alive, or arrive before the first check.
// Preserve independent lock failures and retry interrupted checks with a
// fresh, bounded context. Quarantine honors the job's cancellation too.
func (r *run) cancelBeforeStaging(checkErr error) error {
	if r.w.slot != 0 {
		if !completedLockFailure(checkErr) {
			checkErr = r.recheckCheckoutLock()
		}
		if checkErr != nil {
			return r.w.quarantine(r.ctx, r.token, r.job.ID, checkErr)
		}
	}
	return r.requeue(r.cancelDiag())
}

// record journals the current evidence with an update.
func (r *run) record(u ports.ActiveUpdate) error {
	journal := r.journal
	u.Journal = &journal
	return r.w.update(r.ctx, r.token, u)
}

func (r *run) spec() ports.ProcessSpec {
	return r.w.processSpec(r.job)
}

func jobSpec(reg model.Registration, job model.Job) ports.ProcessSpec {
	return ports.ProcessSpec{
		Argv:       append([]string(nil), job.Request.Argv...),
		Directory:  filepath.Join(reg.Builder.Path, filepath.FromSlash(job.Request.Source.WorkingDir)),
		RunTimeout: job.Request.RunTimeout,
		Log:        ports.LogLocation{StateDir: reg.Repository.StateDir, JobID: job.ID},
	}
}

func (r *run) cancelDiag() model.Diagnostic {
	if errors.Is(context.Cause(r.ctx), errJobCancelled) {
		return model.Diagnostic{Code: "cancelled_before_staging", Message: "Cancellation was requested before staging."}
	}
	if errors.Is(context.Cause(r.ctx), errDispatchHeld) {
		return model.Diagnostic{Code: "pool_dispatch_held", Message: "Pool dispatch was held before staging; the job keeps its place in the queue."}
	}
	return model.Diagnostic{
		Code:    "worker_stopped",
		Message: "The queue worker stopped before staging; the job keeps its place in the queue.",
		Hint:    "Run xq resume to restart dispatch.",
	}
}

func (r *run) cancelEnd() end {
	e := end{outcome: model.OutcomeCancelled, staged: true}
	switch context.Cause(r.ctx) {
	case errJobCancelled:
	case errDispatchHeld:
		e.outcome = model.OutcomeFailed
		e.diag = &model.Diagnostic{Code: "pool_dispatch_held", Message: "Pool dispatch was held before the command was launched."}
	default:
		e.diag = &model.Diagnostic{Code: "worker_stopped", Message: "The queue worker stopped before the command was launched."}
	}
	return e
}

func slotBindingFailed(err error) end {
	return end{outcome: model.OutcomeFailed, staged: true, diag: &model.Diagnostic{
		Code: "slot_unverified", Message: err.Error(),
	}}
}

func checkoutFailure(builder model.Builder, saved *model.SavedCheckout, err error) ports.SafetyResult {
	if errors.Is(err, checkoutlock.ErrUnverified) {
		safety := blocked(model.Diagnostic{
			Code: "checkout_activity_unverified", Message: err.Error(),
			Hint: "Wait for Git to finish or verify that its mutation has stopped, then run xq recover.",
		})
		safety.HoldPool = true
		return safety
	}
	if saved != nil {
		return blocked(restoreDiag(builder, *saved, err))
	}
	return blocked(model.Diagnostic{Code: "checkout_unverified", Message: err.Error()})
}

func blocked(d model.Diagnostic) ports.SafetyResult {
	return ports.SafetyResult{BlockReason: &d}
}

func stateDiag(err error) *model.Diagnostic {
	return &model.Diagnostic{Code: "state_write_failed", Message: fmt.Sprintf("Could not record job progress: %v.", err)}
}

func processDiag(job model.Job, id *model.ProcessIdentity, result model.ProcessResult) model.Diagnostic {
	detail := "its process state"
	if result.Diagnostic != nil {
		detail = result.Diagnostic.Message
	}
	ref := model.JobReference(job.Sequence)
	group := "processes for " + ref
	if id != nil {
		group = fmt.Sprintf("process group %d for %s", id.GroupID, ref)
	}
	if result.Activity == model.ActivityLive {
		return model.Diagnostic{
			Code:    "process_live",
			Message: fmt.Sprintf("Build activity from %s is still running, so the builder was not restored.", group),
			Hint:    "Wait for it to exit or stop it, then run xq recover.",
		}
	}
	return model.Diagnostic{
		Code:    "process_unverified",
		Message: fmt.Sprintf("Termination of %s could not be verified (%s), so the builder was not restored.", group, detail),
		Hint:    "Confirm that no build processes or tool daemons are still working for the job, then run xq recover.",
	}
}

func restoreDiag(builder model.Builder, saved model.SavedCheckout, err error) model.Diagnostic {
	target := "detached HEAD at " + saved.Commit
	if saved.BranchRef != "" {
		target = saved.BranchRef + " at " + saved.Commit
	}
	return model.Diagnostic{
		Code:    "restore_failed",
		Message: fmt.Sprintf("The builder at %s could not be safely restored to %s: %v.", builder.Path, target, err),
		Hint:    "Preserve any changes in the builder, return it to the original checkout, then run xq recover.",
	}
}
