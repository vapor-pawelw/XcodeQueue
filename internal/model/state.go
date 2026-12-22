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
	// PoolSetupLock identifies the inherited Git lock while adding slot 2.
	PoolSetupLock FileIdentity
}

// BuilderBlock retains evidence after a lease ends with unverified safety.
type BuilderBlock struct {
	Token       string
	Diagnostic  Diagnostic
	Active      *ActiveLease
	Maintenance *MaintenanceLease
	Shared      bool // Unverified activity or maintenance can affect every slot.
}

type BuilderSlot struct {
	Identity         WorktreeIdentity
	CheckoutVerified bool
	Active           *ActiveLease
	Block            *BuilderBlock
}

type QueueSnapshot struct {
	Registration     Registration
	Paused           bool
	CheckoutVerified bool
	Active           *ActiveLease
	Maintenance      *MaintenanceLease
	Block            *BuilderBlock
	Slots            []BuilderSlot // Present only in pool mode, in stable slot order.
	Jobs             []Job         // Ascending admission sequence.
}

func (s QueueSnapshot) BuilderSlots() []BuilderSlot {
	if len(s.Slots) != 0 {
		return s.Slots
	}
	return []BuilderSlot{{CheckoutVerified: s.CheckoutVerified, Active: s.Active, Block: s.Block}}
}

func (s QueueSnapshot) LeaseByToken(token string) *ActiveLease {
	for _, slot := range s.BuilderSlots() {
		if slot.Active != nil && slot.Active.Token == token {
			return slot.Active
		}
	}
	return nil
}

func (s QueueSnapshot) DispatchHeld() bool {
	if s.Maintenance != nil && s.Maintenance.PoolSetupLock.Inode != 0 {
		return true
	}
	for _, slot := range s.Slots {
		if slot.Block != nil && slot.Block.Shared {
			return true
		}
	}
	return false
}

func (s QueueSnapshot) CanDispatch() bool {
	if s.Paused || s.Maintenance != nil || s.DispatchHeld() {
		return false
	}
	for _, slot := range s.BuilderSlots() {
		if slot.CheckoutVerified {
			return true
		}
	}
	return false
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

func (s QueueSnapshot) IsBuilderWorktree(path string) bool {
	if path == s.Registration.Builder.Path {
		return true
	}
	for i := 1; i < len(s.Slots); i++ {
		if path == s.Registration.PoolBuilder(i).Path {
			return true
		}
	}
	return false
}

func (s QueueSnapshot) CanUpgradeState() bool {
	if s.Maintenance != nil {
		return false
	}
	for _, slot := range s.BuilderSlots() {
		if slot.Active != nil || slot.Block != nil {
			return false
		}
	}
	return true
}

// PausedAndIdle requires a verified checkout in every slot. Callers must
// also probe live checkout locks before permitting edits or a worker handoff.
func (s QueueSnapshot) PausedAndIdle() bool {
	if !s.Paused || s.Maintenance != nil {
		return false
	}
	for _, slot := range s.BuilderSlots() {
		if !slot.CheckoutVerified || slot.Block != nil || slot.Active != nil {
			return false
		}
	}
	return true
}
