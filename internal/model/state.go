package model

import "time"

// ProcessIdentity identifies a launched OS process and its group. StartID is an
// opaque, platform-specific discriminator used to verify identity before acting.
type ProcessIdentity struct {
	PID     int
	GroupID int
	StartID string
}

type ProcessActivity string

const (
	ActivityStopped    ProcessActivity = "stopped"
	ActivityLive       ProcessActivity = "live"
	ActivityUnverified ProcessActivity = "unverified"
)

type StopReason string

const (
	StopRequested StopReason = "cancelled"
	StopTimedOut  StopReason = "timed_out"
)

type ProcessResult struct {
	ExitedAt     *time.Time
	LastOutputAt *time.Time
	ExitCode     *int
	StopReason   StopReason // Empty on natural exit.
	Activity     ProcessActivity
	Diagnostic   *Diagnostic
}

// RecoveryJournal is written ahead of checkout mutation and child launch.
// The worker updates it under its active lease as evidence becomes available.
type RecoveryJournal struct {
	SavedCheckout  *SavedCheckout
	StageStarted   bool
	LaunchPending  bool // Durable launch intent exists and identity is not yet recorded.
	Process        *ProcessIdentity
	ProcessStopped bool // Process owner confirmed group and relevant tool activity stopped.
}

type ActiveLease struct {
	Token   string // Unique to this specific claim, including after a requeue.
	JobID   string
	Journal RecoveryJournal
}

type MaintenanceLease struct {
	Token string
	Owner ProcessIdentity
}

// BuilderBlock retains evidence after a lease ends with unverified safety.
type BuilderBlock struct {
	Token       string
	Diagnostic  Diagnostic
	Active      *ActiveLease
	Maintenance *MaintenanceLease
}

type QueueSnapshot struct {
	Registration     Registration
	Paused           bool
	CheckoutVerified bool
	Active           *ActiveLease
	Maintenance      *MaintenanceLease
	Block            *BuilderBlock
	Jobs             []Job // Ascending admission sequence.
}

// HasSnapshots reports whether this queue has admitted a snapshot request.
func (s QueueSnapshot) HasSnapshots() bool {
	for _, job := range s.Jobs {
		if job.Request.SourceMode == SourceSnapshot {
			return true
		}
	}
	return false
}
