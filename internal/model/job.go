package model

import (
	"path/filepath"
	"time"
)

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

// IsXcodeBuildExit65 identifies the outer command's result. It is not a
// Bazel exit code or evidence that a nested tool finished. Never infer it
// from shell text, a command argument or the build log.
func IsXcodeBuildExit65(argv []string, code int) bool {
	if code != 65 || len(argv) == 0 {
		return false
	}
	switch filepath.Base(argv[0]) {
	case "xcodebuild":
		return true
	case "xcrun":
		return len(argv) > 1 && argv[1] == "xcodebuild"
	}
	return false
}

// CanCheckBazel is an additional condition on an eligible job recheck.
// The process supervisor must still verify the original client and JVM.
func (j Job) CanCheckBazel() bool {
	if j.ExitCode == nil {
		return false
	}
	return j.Outcome == OutcomeSucceeded && *j.ExitCode == 0 ||
		j.Outcome == OutcomeFailed && IsXcodeBuildExit65(j.Request.Argv, *j.ExitCode)
}

// ClientExitWithSurvivors identifies a completed client, never an
// interrupted launch or an exit inferred from a missing process. Older
// supervisors also reported tool_activity_unverified after a normal
// exit when they had to signal a leftover member of its group. That
// case requires positive evidence of an idle or retired server, even on
// an otherwise empty scan.
func (j Job) ClientExitWithSurvivors() bool {
	if j.Phase != "" || j.CancelRequestedAt != nil || j.Diagnostic == nil || j.ExitCode == nil ||
		j.StartedAt == nil || j.ExitedAt == nil || j.FinishedAt == nil ||
		j.StartedAt.IsZero() || j.ExitedAt.Before(*j.StartedAt) || j.FinishedAt.Before(*j.ExitedAt) {
		return false
	}
	success := j.Outcome == OutcomeSucceeded && *j.ExitCode == 0
	switch j.Diagnostic.Code {
	case DiagEscapedProcesses, DiagServerUnverified:
		return success || j.Outcome == OutcomeFailed && *j.ExitCode > 0
	case DiagToolUnverified:
		return j.CanCheckBazel()
	default:
		return false
	}
}
