package ports

import (
	"context"
	"errors"
	"io"
	"time"

	"xcodequeue/internal/model"
)

var (
	ErrLogUnavailable = errors.New("job log is unavailable")
	ErrLogGap         = errors.New("log rotated faster than it could be followed. Some output may be missing")
	ErrProcessMissing = errors.New("process does not exist")
)

type LogLocation struct {
	StateDir string
	JobID    string
}

type ProcessSpec struct {
	Argv       []string
	Directory  string
	RunTimeout time.Duration // Zero disables the deadline.
	Log        LogLocation
	// Complete checkout for process attribution. Only pools export the slot
	// variables to the child.
	BuilderSlot     string
	BuilderRoot     string
	BuilderIdentity model.FileIdentity
	SlotOutputDir   string
	BazelOutputBase string // Optional path for wrappers. Also set for a single builder.
	// Observed client exit for the daemon check, including a later Inspect
	// of a blocked checkout. Never inferred from a missing process.
	ClientExit *ClientExit
}

type ClientExit struct {
	At   time.Time
	Code int
	// Available for a completed job. The original supervisor writes
	// its private evidence before the worker finalizes the job.
	FinishedAt *time.Time
	// XQ had to stop a group member after client exit or recorded
	// unverified daemon activity. An empty scan cannot clear this block.
	RequireIdleServer bool
	Recheck           *ToolRecheck // Only set for a token-checked job recheck.
}

// NeedsServerProof applies once daemon activity is involved. A nonzero
// result belongs to the outer command and says nothing about a nested
// client. In particular it cannot be interpreted as a Bazel exit code.
func (e ClientExit) NeedsServerProof() bool {
	return e.RequireIdleServer || e.Code != 0
}

// ToolRecheck lets Inspect hold a retired server's startup lock through
// checkout restoration. The runner releases it on success and refusal.
type ToolRecheck struct {
	BazelLocation
	StartupLock  io.Closer
	ProbeFailure *BazelRefusal // Preserve a refused completion check even for a live survivor.
}

// Process is owned by internal/process (XQ-04). The implementation provides
// the controlled build environment, private bounded logs and OS supervision.
type Process interface {
	// LookupIdentity obtains a live process identity for ownership checks.
	// ErrProcessMissing means absence was verified. Unreadable identity
	// returns another error so it cannot be mistaken for absence.
	LookupIdentity(ctx context.Context, pid int) (model.ProcessIdentity, error)

	// Start invokes argv directly. The runner persists launch intent before
	// calling Start and journals the handle's identity as soon as it returns.
	// A non-nil handle always needs supervision, even if err is non-nil.
	// After failed launch with no handle, Activity must indicate whether
	// absence of live build activity was verified. The startup context does
	// not govern a successfully handed-off handle.
	Start(ctx context.Context, spec ProcessSpec) (LaunchResult, error)

	// Inspect reports whether matching group and relevant tool activity still
	// exist. A missing PID alone is not evidence that the build stopped.
	// A nil identity represents an interrupted launch with no saved identity.
	// Inconclusive evidence returns ActivityUnverified, optionally with an error.
	Inspect(ctx context.Context, identity *model.ProcessIdentity, spec ProcessSpec) (model.ProcessActivity, error)
}

type LaunchResult struct {
	Handle   ProcessHandle
	Activity model.ProcessActivity // Meaningful on a failed launch without a handle.
}

type ProcessHandle interface {
	Identity() model.ProcessIdentity
	StartedAt() time.Time
	LastOutputAt() *time.Time // Nil until output bytes arrive.

	// RequestStop is non-blocking and idempotent. Explicit stops and the
	// internally enforced deadline race to set the first stop reason.
	RequestStop()
	Stopping() <-chan struct{} // Closed at the start of cancellation/escalation.
	Done() <-chan struct{}     // Closed when the supervision result is available.

	// Wait returns the final result, including after a supervision error.
	// A nonzero child exit is represented by ExitCode, not an error. Unknown
	// termination must return ActivityUnverified, even if the child has exited.
	Wait() (model.ProcessResult, error)
}

// Logs is separately injectable into the CLI and is owned by internal/process.
// Tail returns up to lines of captured output under a hard byte limit. It
// returns ErrLogUnavailable if no log has been created and rejects lines < 1.
type Logs interface {
	Tail(ctx context.Context, log LogLocation, lines int) ([]byte, error)
}

// LogFollower is the optional streaming capability of a Logs implementation.
type LogFollower interface {
	Follow(log LogLocation, lines int) (LogStream, error)
}

// LogStream belongs to one reader. Its first Drain writes a bounded Tail.
// Later calls write only new bytes, even if the first call found no log.
// ErrLogUnavailable means the log has not been created. ErrLogGap means the
// retained bytes were drained but continuity could not be verified. Both are
// resumable. Call Close when finished, including after a write error.
type LogStream interface {
	Drain(ctx context.Context, out io.Writer) (int64, error)
	Close() error
}
