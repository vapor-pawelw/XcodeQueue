package model

import "time"

type JobPhase string

const (
	PhaseQueued         JobPhase = "queued"
	PhaseStaging        JobPhase = "staging"
	PhaseCheckingAssets JobPhase = "checking_assets"
	PhaseRunning        JobPhase = "running"
	PhaseStopping       JobPhase = "stopping"
	PhaseRestoring      JobPhase = "restoring"
)

type JobOutcome string

const (
	DiagEscapedProcesses = "escaped_processes"
	DiagServerUnverified = "server_activity_unverified"
)

const (
	OutcomeSucceeded JobOutcome = "succeeded"
	OutcomeFailed    JobOutcome = "failed"
	OutcomeCancelled JobOutcome = "cancelled"
	OutcomeTimedOut  JobOutcome = "timed_out"
)

type SourceMode string

const SourceSnapshot SourceMode = "snapshot"

type JobRequest struct {
	RequestID   string     // Optional caller idempotency key.
	Isolated    bool       // Caller attests that the complete command can overlap safely.
	SourceMode  SourceMode // Empty for ordinary HEAD submissions.
	Source      Source
	Argv        []string      // Direct invocation, including the executable.
	WaitTimeout time.Duration // Zero disables the wait deadline.
	RunTimeout  time.Duration // Zero disables the run deadline.
}

type Diagnostic struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Hint    string `json:"hint,omitempty"`
}

type AssetDiagnostic struct {
	Path     string `json:"path"`
	ObjectID string `json:"object_id"` // Full LFS SHA-256, with no algorithm prefix.
	Diagnostic
}

// LFSPayload identifies the bytes named by a pinned LFS pointer.
type LFSPayload struct {
	ObjectID string
	Size     int64
}

// Job is the state record. The CLI projects it to JobStatus for clients.
type Job struct {
	ID                string
	Sequence          uint64
	Request           JobRequest
	Phase             JobPhase
	Outcome           JobOutcome
	AdmittedAt        time.Time
	ClaimedAt         *time.Time
	StartedAt         *time.Time // Actual child launch.
	ExitedAt          *time.Time // Child exit, before checkout restoration.
	FinishedAt        *time.Time // Terminal job transition.
	LastOutputAt      *time.Time
	CancelRequestedAt *time.Time
	ExitCode          *int
	Diagnostic        *Diagnostic
	AssetDiagnostics  []AssetDiagnostic
}

// ClientExitWithSurvivors identifies a completed client, never an
// interrupted launch or an exit inferred from a missing process.
func (j Job) ClientExitWithSurvivors() bool {
	return j.Phase == "" && j.CancelRequestedAt == nil &&
		j.StartedAt != nil && j.ExitedAt != nil && j.FinishedAt != nil &&
		!j.StartedAt.IsZero() && !j.ExitedAt.Before(*j.StartedAt) && !j.FinishedAt.Before(*j.ExitedAt) &&
		j.ExitCode != nil && ((j.Outcome == OutcomeSucceeded && *j.ExitCode == 0) ||
		(j.Outcome == OutcomeFailed && *j.ExitCode > 0)) &&
		j.Diagnostic != nil && (j.Diagnostic.Code == DiagEscapedProcesses || j.Diagnostic.Code == DiagServerUnverified)
}
