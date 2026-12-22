package ports

import (
	"context"
	"errors"
	"time"

	"xcodequeue/internal/model"
)

var (
	ErrStateMissing      = errors.New("queue state is missing")
	ErrInvalidState      = errors.New("queue state is corrupt or unsupported")
	ErrJobNotFound       = errors.New("job not found")
	ErrJobNotQueued      = errors.New("job is no longer queued")
	ErrJobIDConflict     = errors.New("job ID already exists")
	ErrRequestConflict   = errors.New("request ID already used for different input")
	ErrLeaseConflict     = errors.New("queue lease no longer matches")
	ErrInvalidTransition = errors.New("invalid queue state transition")
	ErrMaintenanceDenied = errors.New("builder is unavailable for maintenance")
	ErrCommitUncertain   = errors.New("queue state mutation may have committed")
	ErrStateUpgradeBusy  = errors.New("queue state still contains an active lease, a builder block, or maintenance")
)

// JobLabelSource supplies a lookup scoped to one status or wait report.
// Scheduling and recovery never depend on display metadata.
type JobLabelSource interface {
	JobLabelReader() func(*model.Job) model.JobLabels
}

// Store is owned by internal/store (XQ-03). Each instance is bound to one
// repository's state directory. Each mutating call is one short transaction.
// Invalid state returns ErrInvalidState and must prevent mutations, including
// initialization. Mutations of missing state return ErrStateMissing, except
// Initialize. Invalid updates to valid state return ErrInvalidTransition.
// Errors after replacement that leave durability uncertain wrap
// ErrCommitUncertain. Use Snapshot to reconcile before releasing a job's pin.
type Store interface {
	// Initialize persists the initial healthy, checkout-verified queue after
	// registration. Repeating it with the same registration preserves state.
	Initialize(ctx context.Context, reg model.Registration) error

	// Snapshot reads committed state. Missing state returns ErrStateMissing.
	Snapshot(ctx context.Context) (model.QueueSnapshot, error)

	// Enqueue assigns a sequence and admission time to the candidate (whose
	// ref already exists). Replay returns the original job, with Created false.
	// A reused request key with different input returns ErrRequestConflict.
	// A candidate ID collision with a different job returns ErrJobIDConflict.
	// The caller must hold upgrade ownership when introducing a source mode
	// that changes the on-disk format.
	Enqueue(ctx context.Context, candidateID string, request model.JobRequest, now time.Time) (Admission, error)

	// ExpireWaiting finalizes queued jobs whose wait deadline has arrived and
	// returns those jobs for pin release. It does not claim work or alter a lease.
	ExpireWaiting(ctx context.Context, now time.Time) ([]model.Job, error)

	// Claim expires waiting deadlines, then checks pause, builder health and
	// exclusive ownership and checkout verification before choosing the oldest
	// surviving job. Job is nil when dispatch is unavailable. A successful
	// claim creates an active lease with the supplied unique token and an
	// empty journal, and marks the checkout unverified for other users.
	Claim(ctx context.Context, token string, now time.Time) (ClaimResult, error)

	// UpdateActive applies phase and journal evidence together. A stale token
	// returns ErrLeaseConflict. Omitted fields leave recorded evidence intact.
	UpdateActive(ctx context.Context, token string, update ActiveUpdate) error

	// Requeue restores checkout verification and returns the job to its
	// original position with a diagnostic. It requires a claim that has not
	// attempted staging. In the same transaction, persisted cancellation wins
	// over requeue and finalizes that job instead. Returns the resulting job.
	Requeue(ctx context.Context, token string, diagnostic model.Diagnostic, now time.Time) (model.Job, error)

	// Finalize releases the active lease and saves the outcome and safety
	// result. If cancellation was recorded before finalization, it supplies the
	// job's outcome unless the job already has a verified earlier stop reason.
	// A block retains the lease evidence for recovery.
	Finalize(ctx context.Context, token string, completion Completion) (model.Job, error)

	// Cancel immediately finalizes a queued job or records the active job's
	// cancellation intent. A terminal job is returned unchanged. An unknown
	// ID returns ErrJobNotFound.
	Cancel(ctx context.Context, jobID string, now time.Time) (model.Job, error)

	// CancelGuarded checks the target before cancellation in the same transaction.
	// With ifQueued, active and terminal jobs are left unchanged with an error
	// matching ErrJobNotQueued and ErrInvalidTransition.
	CancelGuarded(ctx context.Context, target JobTarget, ifQueued bool, now time.Time) (model.Job, error)

	// Pause sets pause and, with abort, records active cancellation in the
	// same transaction. The ID is empty when there is no active job to abort.
	Pause(ctx context.Context, abort bool, now time.Time) (abortedJobID string, err error)

	// PauseIfActive pauses dispatch and requests cancellation only if target
	// still owns the active lease and can be cancelled. A mismatch changes nothing.
	PauseIfActive(ctx context.Context, target JobTarget, now time.Time) (abortedJobID string, err error)

	// SetPausedIfQueue changes only dispatch, and only for the registration
	// that produced the queue_token in the caller's status response.
	SetPausedIfQueue(ctx context.Context, paused bool, token string) error

	// Resume clears pause without clearing any builder block or lease.
	// A live conditional pool upgrade that requires pause refuses resume.
	Resume(ctx context.Context) error

	// ResumeIdle clears pause only on the same idle, verified queue.
	// A replacement worker must own the worker lock during this transition.
	ResumeIdle(ctx context.Context, token string) error

	// AcquireMaintenance checks dedicated mode, pause, verified checkout,
	// builder health and both leases in one transaction. If any condition
	// fails, it returns ErrMaintenanceDenied without granting ownership.
	AcquireMaintenance(ctx context.Context, lease model.MaintenanceLease) error

	// EndMaintenance checks ownership and saves the safety result as it
	// releases the maintenance lease.
	EndMaintenance(ctx context.Context, token string, result SafetyResult) error

	// ClearBlock clears the observed block and marks the checkout verified.
	// The caller must have verified the checkout and process state while it
	// owns the recovery session. A changed token returns ErrLeaseConflict.
	ClearBlock(ctx context.Context, blockToken string) error
}

// PoolCondition distinguishes an explicit precondition from ordinary,
// idempotent pool setup. It is never persisted in queue state.
type PoolCondition string

const (
	PoolIfUnregistered PoolCondition = "if-unregistered"
	PoolIfPausedSingle PoolCondition = "if-paused-single"
)

// PoolStore contains the state transitions specific to a two-slot registration.
type PoolStore interface {
	// AcquirePoolSetup checks the requested condition and records maintenance
	// in one transaction. On success, defer release until promotion or cleanup.
	AcquirePoolSetup(context.Context, model.Registration, model.MaintenanceLease, PoolCondition) (release func(), err error)
	EnablePool(context.Context, model.Registration, string, [model.PoolSize]model.WorktreeIdentity, PoolCondition) error
	ClaimSlot(context.Context, int, string, time.Time) (ClaimResult, error)
	QuarantineSlot(context.Context, string, SafetyResult, time.Time) (model.Job, error)
	// LocalizeCheckoutBlock retains the slot's recovery evidence after the
	// caller proves that both Git and the isolated job are quiescent.
	LocalizeCheckoutBlock(context.Context, string, model.Diagnostic) error
}

// JobTarget always uses a stored ID. A nonempty ControlToken additionally
// requires the queue and admission to match the one seen by the caller.
type JobTarget struct {
	ID           string
	ControlToken string
}

type Admission struct {
	Job     model.Job
	Created bool
}

type ClaimResult struct {
	Job     *model.Job // An admitted job newly claimed for staging, if any.
	Expired []model.Job
}

type ActiveUpdate struct {
	Phase        model.JobPhase
	Journal      *model.RecoveryJournal // Complete replacement, including earlier evidence.
	StartedAt    *time.Time
	ExitedAt     *time.Time
	LastOutputAt *time.Time
}

type Completion struct {
	Outcome          model.JobOutcome
	FinishedAt       time.Time
	Process          model.ProcessResult
	Diagnostic       *model.Diagnostic
	AssetDiagnostics []model.AssetDiagnostic
	Safety           SafetyResult
}

// SafetyResult is either checkout-verified and clear, or unverified with a
// block reason. Blocking is independent of the job's outcome.
type SafetyResult struct {
	CheckoutVerified bool
	BlockReason      *model.Diagnostic
	HoldPool         bool // A mutation may still be running outside the worker.
}
