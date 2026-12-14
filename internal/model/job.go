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
	DiagToolUnverified   = "tool_activity_unverified"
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
	Labels      JobLabels  // Optional display metadata, stored separately at admission.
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

// MayCheckDaemonExit is a veto, never evidence of completion. A client
// can propagate Bazel's interrupted status (8) or a shell signal status.
// The same conservative exclusions apply through any number of wrappers.
// Neither the outer executable nor a particular failure code can identify
// a tool or authorize a restore.
func MayCheckDaemonExit(code int) bool {
	return code >= 0 && code < 128 && code != 8
}

// ClientExitWithSurvivors identifies a completed client, never an
// interrupted launch or an exit inferred from a missing process. Older
// supervisors also reported tool_activity_unverified after a normal
// exit when they had to signal a leftover member of its group. That
// case requires positive evidence of an idle or retired server, even on
// an otherwise empty scan. A failed job with only escaped helpers may
// independently prove their exit without any daemon check.
func (j Job) ClientExitWithSurvivors() bool {
	if j.Phase != "" || j.CancelRequestedAt != nil || j.Diagnostic == nil || j.ExitCode == nil ||
		j.StartedAt == nil || j.ExitedAt == nil || j.FinishedAt == nil ||
		j.StartedAt.IsZero() || j.ExitedAt.Before(*j.StartedAt) || j.FinishedAt.Before(*j.ExitedAt) {
		return false
	}
	code := *j.ExitCode
	if !(j.Outcome == OutcomeSucceeded && code == 0 || j.Outcome == OutcomeFailed && code > 0 && code <= 255) {
		return false
	}
	switch j.Diagnostic.Code {
	case DiagEscapedProcesses:
		return true
	case DiagServerUnverified, DiagToolUnverified:
		return MayCheckDaemonExit(code)
	default:
		return false
	}
}
