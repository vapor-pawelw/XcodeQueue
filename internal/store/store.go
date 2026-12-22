// Package store implements the repository-scoped durable queue state (XQ-03).
//
// The store uses two files for queue state:
//
//   - state.json: versioned state (format "xcodequeue-state"),
//     replaced atomically on each committed mutation by writing and syncing a
//     private temporary file, renaming it over the old file and syncing the
//     directory.
//   - state.lock: an empty file that is never replaced, so its inode is stable.
//     Every mutation is one short transaction under an exclusive flock(2) on
//     it; reads take a shared lock. The kernel drops the lock if the holder
//     dies, so a crash cannot leave a stale lock.
//
// A conditional pool upgrade can also hold pool-pause.lock across Git
// operations to keep a paused queue from being resumed during promotion.
//
// The store never resets or repairs a file it cannot validate: it
// returns a *StateError wrapping ports.ErrInvalidState and leaves the file
// unchanged. No transaction calls Git or starts a child process.
package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

var (
	_ ports.Store     = (*Store)(nil)
	_ ports.PoolStore = (*Store)(nil)
)

// Store implements ports.Store for one repository's state directory.
// It is safe for concurrent use by goroutines and processes.
type Store struct {
	dir   string
	hooks hooks
}

// hooks inject faults in tests.
type hooks struct {
	beforeReplace func() error
	afterReplace  func() error
}

// New binds a store to an absolute state directory. The directory is
// created with private permissions by Initialize.
func New(stateDir string) (*Store, error) {
	if !filepath.IsAbs(stateDir) {
		return nil, fmt.Errorf("state directory %q must be an absolute path", stateDir)
	}
	return &Store{dir: filepath.Clean(stateDir)}, nil
}

// Dir returns the state directory.
func (s *Store) Dir() string { return s.dir }

// StatePath returns the durable state file path.
func (s *Store) StatePath() string { return filepath.Join(s.dir, stateFileName) }

// LockPath returns the path of the lock file shared by all transactions.
func (s *Store) LockPath() string { return filepath.Join(s.dir, lockFileName) }

// mutate runs fn in one exclusive transaction and writes the state if fn
// reports a change. With allowMissing, fn receives a nil state when none
// exists yet; otherwise missing state returns ErrStateMissing. Invalid state
// is never passed to fn.
func (s *Store) mutate(ctx context.Context, op string, allowMissing bool, fn func(st *state) (*state, bool, error)) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	if allowMissing {
		if err := os.MkdirAll(s.dir, 0o700); err != nil {
			return fmt.Errorf("%s: create state directory: %w", op, err)
		}
	}
	lock, err := s.acquireLock(ctx, lockExclusive)
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	defer lock.release()

	st, err := s.readState()
	if err != nil && !(allowMissing && errors.Is(err, ports.ErrStateMissing)) {
		return fmt.Errorf("%s: %w", op, err)
	}
	next, changed, err := fn(st)
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	if !changed {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	next.revision++
	if err := s.writeState(next); err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	return nil
}

// Initialize implements ports.Store.
func (s *Store) Initialize(ctx context.Context, reg model.Registration) error {
	if err := validateRegistration(reg); err != nil {
		return fmt.Errorf("initialize queue state: %w: %v", ports.ErrInvalidTransition, err)
	}
	return s.mutate(ctx, "initialize queue state", true, func(st *state) (*state, bool, error) {
		if st != nil {
			if st.snap.Registration != reg {
				return nil, false, fmt.Errorf("%w: state at %s belongs to repository %q with %s builder %s",
					ports.ErrRegistrationConflict, s.StatePath(), st.snap.Registration.Repository.ID,
					st.snap.Registration.Builder.Mode, st.snap.Registration.Builder.Path)
			}
			return st, false, nil
		}
		return initialState(reg), true, nil
	})
}

func initialState(reg model.Registration) *state {
	return &state{
		nextSequence: 1,
		snap: model.QueueSnapshot{
			Registration: reg,
			Slots:        []model.BuilderSlot{{CheckoutVerified: true}},
			Jobs:         []model.Job{},
		},
	}
}

// Snapshot implements ports.Store.
func (s *Store) Snapshot(ctx context.Context) (model.QueueSnapshot, error) {
	return s.snapshot(ctx, s.openSnapshot)
}

// DiagnosticSnapshot reads a single immutable file revision without opening
// (or creating) state.lock. This is only for passive reports, never control.
// Writers publish by atomic replacement. The caller rechecks the block
// against a fresh revision before returning the observation.
func (s *Store) DiagnosticSnapshot(ctx context.Context) (model.QueueSnapshot, error) {
	return s.snapshot(ctx, func(context.Context) (*stateFile, error) { return s.openState() })
}

func (s *Store) snapshot(ctx context.Context, open func(context.Context) (*stateFile, error)) (model.QueueSnapshot, error) {
	const op = "read queue state"
	if err := ctx.Err(); err != nil {
		return model.QueueSnapshot{}, fmt.Errorf("%s: %w", op, err)
	}
	if _, err := os.Stat(s.dir); errors.Is(err, os.ErrNotExist) {
		return model.QueueSnapshot{}, fmt.Errorf("%s: %w: %s; run xq init", op, ports.ErrStateMissing, s.StatePath())
	}
	f, err := open(ctx)
	if err != nil {
		return model.QueueSnapshot{}, fmt.Errorf("%s: %w", op, err)
	}
	defer f.Close()
	st, err := f.read()
	if err != nil {
		return model.QueueSnapshot{}, fmt.Errorf("%s: %w", op, err)
	}
	if err := ctx.Err(); err != nil {
		return model.QueueSnapshot{}, fmt.Errorf("%s: %w", op, err)
	}
	snap := st.snap
	if !st.pool {
		slot := snap.Slots[0]
		snap.Slots = nil
		snap.CheckoutVerified, snap.Active, snap.Block = slot.CheckoutVerified, slot.Active, slot.Block
	}
	return snap, nil
}

// Enqueue implements ports.Store.
func (s *Store) Enqueue(ctx context.Context, candidateID string, request model.JobRequest, now time.Time) (Admission, error) {
	if err := validJobID(candidateID); err != nil {
		return Admission{}, fmt.Errorf("enqueue: %w: %v", ports.ErrInvalidTransition, err)
	}
	if err := validateRequest(request); err != nil {
		return Admission{}, fmt.Errorf("enqueue: %w: %v", ports.ErrInvalidTransition, err)
	}
	if now.IsZero() {
		return Admission{}, fmt.Errorf("enqueue: %w: admission time is required", ports.ErrInvalidTransition)
	}
	request = cloneRequest(request)
	var result Admission
	err := s.mutate(ctx, "enqueue", false, func(st *state) (*state, bool, error) {
		if request.Isolated && !st.pool {
			return nil, false, fmt.Errorf("%w: --isolated requires a builder pool; see xq init --builder-pool", ports.ErrInvalidTransition)
		}
		if request.RequestID != "" {
			for i := range st.snap.Jobs {
				j := &st.snap.Jobs[i]
				if j.Request.RequestID != request.RequestID {
					continue
				}
				if !sameRequest(j.Request, request) {
					return nil, false, fmt.Errorf("%w: request %q was admitted as job %s",
						ports.ErrRequestConflict, request.RequestID, j.ID)
				}
				result = Admission{Job: *j, Created: false}
				return st, false, nil
			}
		}
		if findJob(st, candidateID) != nil {
			return nil, false, fmt.Errorf("%w: %s", ports.ErrJobIDConflict, candidateID)
		}
		if request.SourceMode == model.SourceSnapshot {
			if st.snap.IsBuilderWorktree(request.Source.Worktree) {
				return nil, false, ports.ErrSnapshotSourceBuilder
			}
			if !st.snap.HasSnapshots() && !st.snap.CanUpgradeState() {
				// Maintenance can acquire its state lease independently of the
				// worker lock. Recheck under the state lock before the first v3 write.
				return nil, false, ports.ErrStateUpgradeBusy
			}
		}
		job := model.Job{
			ID:         candidateID,
			Sequence:   st.nextSequence,
			Request:    request,
			Phase:      model.PhaseQueued,
			AdmittedAt: now.UTC(),
		}
		st.nextSequence++
		st.snap.Jobs = append(st.snap.Jobs, job)
		result = Admission{Job: job, Created: true}
		return st, true, nil
	})
	if err != nil {
		return Admission{}, err
	}
	return result, nil
}

// ExpireWaiting implements ports.Store.
func (s *Store) ExpireWaiting(ctx context.Context, now time.Time) ([]model.Job, error) {
	var expired []model.Job
	err := s.mutate(ctx, "expire waiting jobs", false, func(st *state) (*state, bool, error) {
		expired = expireWaiting(&st.snap, now.UTC())
		return st, len(expired) != 0, nil
	})
	if err != nil {
		return nil, err
	}
	return expired, nil
}

// Claim implements ports.Store.
func (s *Store) Claim(ctx context.Context, token string, now time.Time) (ClaimResult, error) {
	return s.claim(ctx, 0, token, now, false)
}

func (s *Store) ClaimSlot(ctx context.Context, index int, token string, now time.Time) (ClaimResult, error) {
	return s.claim(ctx, index, token, now, true)
}

func (s *Store) claim(ctx context.Context, index int, token string, now time.Time, pool bool) (ClaimResult, error) {
	if token == "" {
		return ClaimResult{}, fmt.Errorf("claim: %w: a lease token is required", ports.ErrInvalidTransition)
	}
	now = now.UTC()
	var result ClaimResult
	err := s.mutate(ctx, "claim", false, func(st *state) (*state, bool, error) {
		snap := &st.snap
		if st.pool != pool || index < 0 || index >= len(snap.Slots) {
			return nil, false, fmt.Errorf("%w: claim does not match the queue's builder configuration", ports.ErrInvalidTransition)
		}
		if usedToken(snap, token) {
			return nil, false, fmt.Errorf("%w: lease token is already in use", ports.ErrInvalidTransition)
		}
		result.Expired = expireWaiting(snap, now)
		changed := len(result.Expired) != 0

		slot := &snap.Slots[index]
		if !slot.CheckoutVerified || !snap.CanDispatch() {
			return st, changed, nil
		}
		active := false
		for _, other := range snap.Slots {
			if other.Active != nil {
				active = true
				if !findJob(st, other.Active.JobID).Request.Isolated {
					return st, changed, nil
				}
			}
		}
		for i := range snap.Jobs {
			j := &snap.Jobs[i]
			if j.Phase != model.PhaseQueued {
				continue
			}
			if active && !j.Request.Isolated {
				return st, changed, nil // The FIFO head waits for all active work.
			}
			j.Phase = model.PhaseStaging
			j.ClaimedAt = timePtr(now)
			j.Diagnostic = nil // A requeue reason no longer applies.
			slot.Active = &model.ActiveLease{Token: token, JobID: j.ID}
			slot.CheckoutVerified = false
			claimed := *j
			result.Job = &claimed
			return st, true, nil
		}
		return st, changed, nil
	})
	if err != nil {
		return ClaimResult{}, err
	}
	return result, nil
}

func expireWaiting(snap *model.QueueSnapshot, now time.Time) []model.Job {
	var expired []model.Job
	for i := range snap.Jobs {
		j := &snap.Jobs[i]
		if j.Phase != model.PhaseQueued || j.Request.WaitTimeout <= 0 || now.Before(j.AdmittedAt.Add(j.Request.WaitTimeout)) {
			continue
		}
		j.Phase = ""
		j.Outcome = model.OutcomeTimedOut
		j.FinishedAt = timePtr(now)
		j.Diagnostic = &model.Diagnostic{
			Code:    "wait_timeout",
			Message: fmt.Sprintf("The job waited longer than its queue timeout of %s.", j.Request.WaitTimeout),
			Hint:    "Resubmit the command when the builder is available, or use a longer --wait-timeout.",
		}
		expired = append(expired, *j)
	}
	return expired
}

// UpdateActive implements ports.Store.
func (s *Store) UpdateActive(ctx context.Context, token string, update ActiveUpdate) error {
	if update.Phase != "" && phaseRank(update.Phase) < 1 {
		return fmt.Errorf("update active job: %w: phase %q is not an active phase", ports.ErrInvalidTransition, update.Phase)
	}
	return s.mutate(ctx, "update active job", false, func(st *state) (*state, bool, error) {
		job, slot, err := activeJob(st, token)
		if err != nil {
			return nil, false, err
		}
		lease := slot.Active
		if update.Phase != "" {
			if phaseRank(update.Phase) < phaseRank(job.Phase) {
				return nil, false, fmt.Errorf("%w: job %s cannot move from %s back to %s",
					ports.ErrInvalidTransition, job.ID, job.Phase, update.Phase)
			}
			job.Phase = update.Phase
		}
		if update.Journal != nil {
			next := cloneJournal(*update.Journal)
			if err := checkJournal(lease.Journal, next); err != nil {
				return nil, false, fmt.Errorf("%w: job %s: %v", ports.ErrInvalidTransition, job.ID, err)
			}
			lease.Journal = next
		}
		if err := setOnce(&job.StartedAt, update.StartedAt, "start time"); err != nil {
			return nil, false, fmt.Errorf("%w: job %s: %v", ports.ErrInvalidTransition, job.ID, err)
		}
		if err := setOnce(&job.ExitedAt, update.ExitedAt, "exit time"); err != nil {
			return nil, false, fmt.Errorf("%w: job %s: %v", ports.ErrInvalidTransition, job.ID, err)
		}
		setLatest(&job.LastOutputAt, update.LastOutputAt)
		return st, true, nil
	})
}

// Requeue implements ports.Store.
func (s *Store) Requeue(ctx context.Context, token string, diagnostic model.Diagnostic, now time.Time) (model.Job, error) {
	return s.requeue(ctx, token, diagnostic, now, nil)
}

func (s *Store) QuarantineSlot(ctx context.Context, token string, safety SafetyResult, now time.Time) (model.Job, error) {
	if err := checkSafety(safety); err != nil || safety.CheckoutVerified {
		return model.Job{}, fmt.Errorf("quarantine: %w: checkout requires a block reason", ports.ErrInvalidTransition)
	}
	return s.requeue(ctx, token, *safety.BlockReason, now, &safety)
}

func (s *Store) requeue(ctx context.Context, token string, diagnostic model.Diagnostic, now time.Time, quarantine *SafetyResult) (model.Job, error) {
	if diagnostic.Code == "" {
		return model.Job{}, fmt.Errorf("requeue: %w: a diagnostic code is required", ports.ErrInvalidTransition)
	}
	now = now.UTC()
	var result model.Job
	err := s.mutate(ctx, "requeue", false, func(st *state) (*state, bool, error) {
		job, slot, err := activeJob(st, token)
		if err != nil {
			return nil, false, err
		}
		if quarantine != nil && !st.pool {
			return nil, false, fmt.Errorf("%w: slot quarantine requires a pool", ports.ErrInvalidTransition)
		}
		journal := slot.Active.Journal
		if job.Phase != model.PhaseStaging || journal.StageStarted || journal.LaunchPending ||
			journal.Process != nil || job.StartedAt != nil {
			return nil, false, fmt.Errorf("%w: job %s already attempted staging or launch; finalize it instead",
				ports.ErrInvalidTransition, job.ID)
		}
		if job.CancelRequestedAt != nil {
			job.Phase = ""
			job.Outcome = model.OutcomeCancelled
			job.FinishedAt = timePtr(now)
		} else {
			job.Phase = model.PhaseQueued
			job.ClaimedAt = nil
			diag := diagnostic
			job.Diagnostic = &diag
		}
		slot.Active = nil
		if quarantine != nil {
			applySafety(slot, *quarantine, token, nil, nil, quarantine.HoldPool)
		} else {
			slot.CheckoutVerified = true // Staging never mutated the builder.
		}
		result = *job
		return st, true, nil
	})
	if err != nil {
		return model.Job{}, err
	}
	return result, nil
}

// Finalize implements ports.Store.
func (s *Store) Finalize(ctx context.Context, token string, c Completion) (model.Job, error) {
	if !validOutcome(c.Outcome) {
		return model.Job{}, fmt.Errorf("finalize: %w: outcome %q is not terminal", ports.ErrInvalidTransition, c.Outcome)
	}
	if c.FinishedAt.IsZero() {
		return model.Job{}, fmt.Errorf("finalize: %w: finish time is required", ports.ErrInvalidTransition)
	}
	if err := checkSafety(c.Safety); err != nil {
		return model.Job{}, fmt.Errorf("finalize: %w: %v", ports.ErrInvalidTransition, err)
	}
	if c.Safety.CheckoutVerified && (c.Process.Activity == model.ActivityLive || c.Process.Activity == model.ActivityUnverified) {
		return model.Job{}, fmt.Errorf("finalize: %w: process activity is %s, so the builder cannot be released as safe",
			ports.ErrInvalidTransition, c.Process.Activity)
	}
	var result model.Job
	err := s.mutate(ctx, "finalize", false, func(st *state) (*state, bool, error) {
		job, slot, err := activeJob(st, token)
		if err != nil {
			return nil, false, err
		}
		outcome := c.Outcome
		timedOutFirst := c.Outcome == model.OutcomeTimedOut && c.Process.StopReason == model.StopTimedOut
		if job.CancelRequestedAt != nil && !timedOutFirst {
			outcome = model.OutcomeCancelled
		}
		job.Phase = ""
		job.Outcome = outcome
		job.FinishedAt = timePtr(c.FinishedAt.UTC())
		if job.ExitedAt == nil {
			job.ExitedAt = utcPtr(c.Process.ExitedAt)
		}
		setLatest(&job.LastOutputAt, c.Process.LastOutputAt)
		if c.Process.ExitCode != nil {
			job.ExitCode = intPtr(c.Process.ExitCode)
		}
		diag := c.Diagnostic
		if diag == nil {
			diag = c.Process.Diagnostic
		}
		job.Diagnostic = nil
		if diag != nil {
			d := *diag
			job.Diagnostic = &d
		}
		job.AssetDiagnostics = append([]model.AssetDiagnostic(nil), c.AssetDiagnostics...)

		lease := *slot.Active
		if c.Process.Activity == model.ActivityStopped {
			lease.Journal.ProcessStopped = true
		}
		slot.Active = nil
		shared := st.pool && (c.Safety.HoldPool || !job.Request.Isolated || c.Process.Activity == model.ActivityLive ||
			c.Process.Activity == model.ActivityUnverified)
		applySafety(slot, c.Safety, lease.Token, &lease, nil, shared)
		result = *job
		return st, true, nil
	})
	if err != nil {
		return model.Job{}, err
	}
	return result, nil
}

// Cancel implements ports.Store.
func (s *Store) Cancel(ctx context.Context, jobID string, now time.Time) (model.Job, error) {
	return s.CancelGuarded(ctx, ports.JobTarget{ID: jobID}, false, now)
}

func checkControlToken(st *state, job *model.Job, token string) error {
	if token != "" && job.ControlToken(st.snap.Registration.Repository) != token {
		return fmt.Errorf("%w: the queue or job changed. No changes were made. Check xq status and try again", ports.ErrInvalidTransition)
	}
	return nil
}

// CancelGuarded implements ports.Store.
func (s *Store) CancelGuarded(ctx context.Context, target ports.JobTarget, ifQueued bool, now time.Time) (model.Job, error) {
	now = now.UTC()
	var result model.Job
	err := s.mutate(ctx, "cancel", false, func(st *state) (*state, bool, error) {
		job := findJob(st, target.ID)
		if job == nil {
			return nil, false, fmt.Errorf("%w: %s", ports.ErrJobNotFound, target.ID)
		}
		if err := checkControlToken(st, job, target.ControlToken); err != nil {
			return nil, false, err
		}
		if ifQueued && job.Phase != model.PhaseQueued {
			return nil, false, fmt.Errorf("%w: %w", ports.ErrInvalidTransition, ports.ErrJobNotQueued)
		}
		changed := false
		switch {
		case job.Outcome != "":
		case job.Phase == model.PhaseQueued:
			job.Phase = ""
			job.Outcome = model.OutcomeCancelled
			job.CancelRequestedAt = timePtr(now)
			job.FinishedAt = timePtr(now)
			changed = true
		case job.CancelRequestedAt == nil:
			job.CancelRequestedAt = timePtr(now)
			changed = true
		}
		result = *job
		return st, changed, nil
	})
	if err != nil {
		return model.Job{}, err
	}
	return result, nil
}

// Pause implements ports.Store.
func (s *Store) Pause(ctx context.Context, abort bool, now time.Time) (string, error) {
	return s.pause(ctx, abort, ports.JobTarget{}, now, "")
}

// PauseIfActive implements ports.Store.
func (s *Store) PauseIfActive(ctx context.Context, target ports.JobTarget, now time.Time) (string, error) {
	if target.ID == "" {
		return "", fmt.Errorf("%w: expected job ID is empty", ports.ErrInvalidTransition)
	}
	return s.pause(ctx, true, target, now, "")
}

// SetPausedIfQueue implements ports.Store. Never let a delayed control in
// one checkout redirect to a different registration at command startup.
func (s *Store) SetPausedIfQueue(ctx context.Context, paused bool, token string) error {
	if token == "" {
		return fmt.Errorf("%w: expected queue token is empty", ports.ErrInvalidTransition)
	}
	if paused {
		_, err := s.pause(ctx, false, ports.JobTarget{}, time.Time{}, token)
		return err
	}
	return s.resume(ctx, token, false)
}

func checkDispatchToken(st *state, token string) error {
	if token != "" && st.snap.DispatchToken() != token {
		return fmt.Errorf("%w: the queue changed. Check xq status and try again", ports.ErrInvalidTransition)
	}
	return nil
}

func (s *Store) pause(ctx context.Context, abort bool, expected ports.JobTarget, now time.Time, token string) (string, error) {
	now = now.UTC()
	var aborted string
	err := s.mutate(ctx, "pause", false, func(st *state) (*state, bool, error) {
		if err := checkDispatchToken(st, token); err != nil {
			return st, false, err
		}
		var target *model.Job
		if abort {
			for _, slot := range st.snap.Slots {
				a := slot.Active
				if a == nil || (expected.ID != "" && a.JobID != expected.ID) {
					continue
				}
				if target != nil {
					return st, false, fmt.Errorf("%w: multiple jobs are active. Use xq pause --abort --if-active JOB", ports.ErrInvalidTransition)
				}
				target = findJob(st, a.JobID)
			}
		}
		if expected.ID != "" {
			if target == nil {
				return st, false, fmt.Errorf("%w: the active job changed. Check xq status and try again", ports.ErrInvalidTransition)
			}
			if err := checkControlToken(st, target, expected.ControlToken); err != nil {
				return st, false, err
			}
			switch target.Phase {
			case model.PhaseStaging, model.PhaseCheckingAssets, model.PhaseRunning:
			default:
				return st, false, fmt.Errorf("%w: the active job can no longer be cancelled. Check xq status and try again", ports.ErrInvalidTransition)
			}
		}
		changed := !st.snap.Paused
		st.snap.Paused = true
		if target != nil {
			aborted = target.ID
			if target.CancelRequestedAt == nil {
				target.CancelRequestedAt = timePtr(now)
				changed = true
			}
		}
		return st, changed, nil
	})
	if err != nil {
		return "", err
	}
	return aborted, nil
}

// Resume implements ports.Store.
func (s *Store) Resume(ctx context.Context) error {
	return s.resume(ctx, "", false)
}

// ResumeIdle checks the handoff preconditions in the dispatch transaction.
func (s *Store) ResumeIdle(ctx context.Context, token string) error {
	if token == "" {
		return fmt.Errorf("%w: expected queue token is empty", ports.ErrInvalidTransition)
	}
	return s.resume(ctx, token, true)
}

func (s *Store) resume(ctx context.Context, token string, idleOnly bool) error {
	return s.mutate(ctx, "resume", false, func(st *state) (*state, bool, error) {
		if err := checkDispatchToken(st, token); err != nil {
			return st, false, err
		}
		if idleOnly && !st.snap.PausedAndIdle() {
			return st, false, fmt.Errorf("%w: the queue must still be paused, idle and verified", ports.ErrInvalidTransition)
		}
		if m := st.snap.Maintenance; st.snap.Paused && m != nil && m.PoolSetupLock.Inode != 0 {
			// A paused upgrade has reserved this queue. Never wait here
			// while holding state.lock, which promotion also needs.
			lock, err := s.tryPoolPauseLock(ctx)
			if err != nil {
				return nil, false, err
			}
			lock.release()
		}
		changed := st.snap.Paused
		st.snap.Paused = false
		return st, changed, nil
	})
}

// AcquireMaintenance implements ports.Store. Retrying with the lease that is
// already held succeeds, so a caller can retry after an uncertain commit.
func (s *Store) AcquireMaintenance(ctx context.Context, lease model.MaintenanceLease) error {
	return s.acquireMaintenance(ctx, lease, nil, "")
}

func (s *Store) acquireMaintenance(ctx context.Context, lease model.MaintenanceLease, reg *model.Registration, condition ports.PoolCondition) error {
	setup := reg != nil
	if lease.Token == "" || setup != (lease.PoolSetupLock.Inode != 0) {
		return fmt.Errorf("acquire maintenance: %w: a lease token and matching setup evidence are required", ports.ErrInvalidTransition)
	}
	fresh := condition == ports.PoolIfUnregistered
	return s.mutate(ctx, "acquire maintenance", fresh, func(st *state) (*state, bool, error) {
		if fresh {
			if st != nil {
				return nil, false, fmt.Errorf("%w: queue state already exists", ports.ErrRegistrationConflict)
			}
			st = initialState(*reg)
		}
		snap := &st.snap
		if setup && snap.Registration != *reg {
			return nil, false, fmt.Errorf("%w: queue state differs from the builder registration", ports.ErrRegistrationConflict)
		}
		if condition == ports.PoolIfPausedSingle && !snap.Paused {
			return nil, false, fmt.Errorf("%w: the queue must be paused. Run xq pause and wait for the worker to exit", ports.ErrMaintenanceDenied)
		}
		if m := snap.Maintenance; m != nil && *m == lease {
			return st, false, nil
		}
		var reason string
		switch {
		case snap.Registration.Builder.Mode != model.BuilderDedicated:
			reason = "maintenance requires a dedicated builder"
		case setup && st.pool:
			reason = "the builder pool is already enabled"
		case !snap.Paused && (!setup || len(snap.Jobs) != 0):
			reason = "the queue must be paused"
		case snap.Maintenance != nil:
			reason = "another maintenance operation holds the builder"
		case usedToken(snap, lease.Token):
			return nil, false, fmt.Errorf("%w: lease token is already in use", ports.ErrInvalidTransition)
		}
		if reason == "" {
			reason = unavailableBuilder(snap.Slots)
		}
		if reason != "" {
			return nil, false, fmt.Errorf("%w: %s", ports.ErrMaintenanceDenied, reason)
		}
		l := lease
		snap.Maintenance = &l
		return st, true, nil
	})
}

// EndMaintenance implements ports.Store.
func (s *Store) EndMaintenance(ctx context.Context, token string, result SafetyResult) error {
	if err := checkSafety(result); err != nil {
		return fmt.Errorf("end maintenance: %w: %v", ports.ErrInvalidTransition, err)
	}
	return s.mutate(ctx, "end maintenance", false, func(st *state) (*state, bool, error) {
		m := st.snap.Maintenance
		if m == nil || m.Token != token {
			return nil, false, fmt.Errorf("%w: maintenance lease %q is not held", ports.ErrLeaseConflict, token)
		}
		lease := *m
		st.snap.Maintenance = nil
		applySafety(&st.snap.Slots[0], result, lease.Token, nil, &lease, st.pool)
		return st, true, nil
	})
}

// ClearBlock implements ports.Store.
func (s *Store) ClearBlock(ctx context.Context, blockToken string) error {
	return s.mutate(ctx, "clear builder block", false, func(st *state) (*state, bool, error) {
		for i := range st.snap.Slots {
			slot := &st.snap.Slots[i]
			if slot.Block != nil && slot.Block.Token == blockToken {
				slot.Block = nil
				slot.CheckoutVerified = true
				return st, true, nil
			}
		}
		return nil, false, fmt.Errorf("%w: builder block %q is not current", ports.ErrLeaseConflict, blockToken)
	})
}

// Aliases keep the method signatures readable.
type (
	Admission    = ports.Admission
	ClaimResult  = ports.ClaimResult
	ActiveUpdate = ports.ActiveUpdate
	Completion   = ports.Completion
	SafetyResult = ports.SafetyResult
)

func findJob(st *state, id string) *model.Job {
	for i := range st.snap.Jobs {
		if st.snap.Jobs[i].ID == id {
			return &st.snap.Jobs[i]
		}
	}
	return nil
}

func activeJob(st *state, token string) (*model.Job, *model.BuilderSlot, error) {
	for i := range st.snap.Slots {
		slot := &st.snap.Slots[i]
		if slot.Active != nil && slot.Active.Token == token {
			return findJob(st, slot.Active.JobID), slot, nil
		}
	}
	return nil, nil, fmt.Errorf("%w: lease %q does not own a builder", ports.ErrLeaseConflict, token)
}

func usedToken(s *model.QueueSnapshot, token string) bool {
	for _, slot := range s.Slots {
		if (slot.Active != nil && slot.Active.Token == token) || (slot.Block != nil && slot.Block.Token == token) {
			return true
		}
	}
	return s.Maintenance != nil && s.Maintenance.Token == token
}

func unavailableBuilder(slots []model.BuilderSlot) string {
	for _, slot := range slots {
		switch {
		case slot.Block != nil:
			return "the builder is blocked: " + slot.Block.Diagnostic.Message
		case slot.Active != nil:
			return "job " + slot.Active.JobID + " holds the builder"
		case !slot.CheckoutVerified:
			return "the builder checkout is not verified"
		}
	}
	return ""
}

func sameRequest(a, b model.JobRequest) bool {
	// A retry may phrase the title differently. Never start a second job
	// or replace the labels attached to the original admission.
	return a.SourceMode == b.SourceMode && a.Source == b.Source && a.Isolated == b.Isolated &&
		a.WaitTimeout == b.WaitTimeout &&
		a.RunTimeout == b.RunTimeout && reflect.DeepEqual(a.Argv, b.Argv)
}

func cloneRequest(r model.JobRequest) model.JobRequest {
	r.Argv = append([]string{}, r.Argv...)
	return r
}

func cloneJournal(j model.RecoveryJournal) model.RecoveryJournal {
	if j.SavedCheckout != nil {
		c := *j.SavedCheckout
		j.SavedCheckout = &c
	}
	if j.Process != nil {
		p := *j.Process
		j.Process = &p
	}
	return j
}

// checkJournal keeps recovery evidence append-only within one lease.
func checkJournal(old, next model.RecoveryJournal) error {
	if err := validateJournal(next); err != nil {
		return err
	}
	if old.SavedCheckout != nil && (next.SavedCheckout == nil || *next.SavedCheckout != *old.SavedCheckout) {
		return errors.New("the saved checkout cannot be removed or changed")
	}
	if old.StageStarted && !next.StageStarted {
		return errors.New("staging intent cannot be withdrawn")
	}
	if old.Process != nil && (next.Process == nil || *next.Process != *old.Process) {
		return errors.New("the recorded process identity cannot be removed or changed")
	}
	if old.ProcessStopped && !next.ProcessStopped {
		return errors.New("confirmed process quiescence cannot be withdrawn")
	}
	return nil
}

func checkSafety(r SafetyResult) error {
	switch {
	case r.CheckoutVerified && (r.BlockReason != nil || r.HoldPool):
		return errors.New("a verified checkout cannot also carry a block reason")
	case !r.CheckoutVerified && (r.BlockReason == nil || r.BlockReason.Code == ""):
		return errors.New("an unverified checkout requires a block reason with a code")
	}
	return nil
}

// applySafety records the result of a released lease. An unverified result
// blocks the builder and keeps the lease evidence for recovery.
func applySafety(s *model.BuilderSlot, r SafetyResult, token string, active *model.ActiveLease, maint *model.MaintenanceLease, shared bool) {
	if r.CheckoutVerified {
		s.CheckoutVerified = true
		return
	}
	s.CheckoutVerified = false
	s.Block = &model.BuilderBlock{
		Token:       token,
		Diagnostic:  *r.BlockReason,
		Active:      active,
		Maintenance: maint,
		Shared:      shared,
	}
}

func setOnce(dst **time.Time, v *time.Time, what string) error {
	if v == nil {
		return nil
	}
	u := v.UTC()
	if *dst != nil {
		if !(*dst).Equal(u) {
			return fmt.Errorf("the %s is already recorded", what)
		}
		return nil
	}
	*dst = &u
	return nil
}

func setLatest(dst **time.Time, v *time.Time) {
	if v == nil {
		return
	}
	if u := v.UTC(); *dst == nil || u.After(**dst) {
		*dst = &u
	}
}

func timePtr(t time.Time) *time.Time { return &t }
