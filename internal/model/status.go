package model

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"time"
)

// StatusSchemaVersion applies to public CLI status JSON, independently of the
// version used by the state store.
const (
	StatusSchemaVersion     = 1
	PoolStatusSchemaVersion = 2
)

// DispatchState describes queue-wide restrictions on starting jobs. An enabled
// queue can be busy. The worker still enforces slot availability, FIFO order
// and isolation when claiming a particular job.
type DispatchState string

const (
	DispatchEnabled     DispatchState = "enabled"
	DispatchPaused      DispatchState = "paused"
	DispatchBlocked     DispatchState = "blocked"
	DispatchMaintenance DispatchState = "maintenance"
)

func (s QueueSnapshot) DispatchState() DispatchState {
	if s.Maintenance != nil {
		return DispatchMaintenance
	}
	if s.DispatchHeld() {
		return DispatchBlocked
	}
	for _, slot := range s.BuilderSlots() {
		// A busy slot is expected to be unverified until restoration.
		if slot.Block == nil && (slot.CheckoutVerified || slot.Active != nil) {
			if s.Paused {
				return DispatchPaused
			}
			return DispatchEnabled
		}
	}
	return DispatchBlocked
}

// JobReference formats a durable admission sequence for CLI clients.
func JobReference(sequence uint64) string {
	return "job-" + strconv.FormatUint(sequence, 10)
}

// ControlToken identifies one admission in one queue across phase changes and
// linked worktrees. It is a stale-action guard, not an authorization secret.
func (job Job) ControlToken(repo Repository) string {
	sum := sha256.Sum256([]byte("xq-job-v1\x00" + repo.ID + "\x00" + repo.StateDir + "\x00" +
		job.ID + "\x00" + JobReference(job.Sequence) + "\x00" + job.AdmittedAt.UTC().Format(time.RFC3339Nano)))
	return hex.EncodeToString(sum[:])
}

// ActiveJobReference returns the public reference for the current lease.
func ActiveJobReference(snapshot QueueSnapshot) string {
	if snapshot.Active != nil {
		for _, job := range snapshot.Jobs {
			if job.ID == snapshot.Active.JobID {
				return JobReference(job.Sequence)
			}
		}
	}
	return ""
}

// DispatchToken binds a displayed pause or resume action to this registration.
// All linked checkouts of the same queue agree. Job progress, history filtering,
// and pause state are deliberately absent. Changing to a pool invalidates the
// single-builder controls. No persistent format change is necessary.
func (s QueueSnapshot) DispatchToken() string {
	r := s.Registration
	sum := sha256.Sum256([]byte("xq-queue-v1\x00" + r.Repository.ID + "\x00" +
		r.Repository.GitCommonDir + "\x00" + r.Repository.StateDir + "\x00" +
		string(r.Builder.Mode) + "\x00" + r.Builder.Path + "\x00" + strconv.Itoa(len(s.BuilderSlots()))))
	return hex.EncodeToString(sum[:])
}

// JobRecheck binds a one-job retry to the original queue, admission, slot
// and block. Returning a token only permits another verification. The worker
// must still prove process and checkout safety under exclusive ownership.
func (s QueueSnapshot) JobRecheck(job Job) (int, string) {
	if !job.ClientExitWithSurvivors() || s.Maintenance != nil || s.Active != nil {
		return -1, ""
	}
	// Keep existing tokens valid across a CLI update. The token scopes
	// verification to this lease. Only the supervisor can verify a server.
	domain := "xq-recheck-v1"
	if job.Outcome == OutcomeFailed {
		domain = "xq-recheck-failed-v1\x00" + strconv.Itoa(*job.ExitCode)
		if job.Diagnostic.Code != DiagEscapedProcesses {
			domain += "\x00" + job.Diagnostic.Code
		}
	}
	index := -1
	var block *BuilderBlock
	for i, slot := range s.BuilderSlots() {
		if slot.Active != nil {
			return -1, ""
		}
		b := slot.Block
		if b == nil || b.Active == nil || b.Active.JobID != job.ID {
			continue
		}
		j := b.Active.Journal
		if index >= 0 || slot.CheckoutVerified || b.Diagnostic.Code != "process_unverified" ||
			b.Token == "" || b.Active.Token != b.Token || b.Maintenance != nil ||
			!j.StageStarted || j.SavedCheckout == nil || j.Process == nil || j.ProcessStopped || j.LaunchPending ||
			j.Process.PID <= 1 || j.Process.GroupID != j.Process.PID || j.Process.StartID == "" {
			return -1, ""
		}
		index, block = i, b
	}
	if block == nil {
		return -1, ""
	}
	sum := sha256.Sum256([]byte(domain + "\x00" + s.DispatchToken() + "\x00" +
		job.ControlToken(s.Registration.Repository) + "\x00" + SlotID(index) + "\x00" + block.Token))
	return index, hex.EncodeToString(sum[:])
}

type QueueStatus struct {
	QueueToken    string              `json:"queue_token,omitempty"`
	GuardedAbort  bool                `json:"guarded_abort,omitempty"`
	GuardedCancel bool                `json:"guarded_cancel,omitempty"`
	SchemaVersion int                 `json:"schema_version"`
	Paused        bool                `json:"paused"`
	DispatchState DispatchState       `json:"dispatch_state,omitempty"`
	Builder       BuilderStatus       `json:"builder"`
	ReadyToEdit   bool                `json:"ready_to_edit"`
	ActiveJobID   string              `json:"active_job_id,omitempty"`
	ActiveJobIDs  []string            `json:"active_job_ids,omitempty"`
	Builders      []BuilderSlotStatus `json:"builders,omitempty"`
	DispatchHeld  bool                `json:"dispatch_held,omitempty"`
	Jobs          []JobStatus         `json:"jobs"`
	// OmittedHistory counts completed jobs hidden by an explicit history limit.
	OmittedHistory int `json:"omitted_history,omitempty"`
}

type BuilderStatus struct {
	Mode        BuilderMode   `json:"mode"`
	Path        string        `json:"path"`
	Health      BuilderHealth `json:"health"`
	BlockReason *Diagnostic   `json:"block_reason,omitempty"`
}

type BuilderSlotStatus struct {
	ID               string        `json:"id"`
	Path             string        `json:"path"`
	OutputDir        string        `json:"output_dir"`
	Health           BuilderHealth `json:"health"`
	CheckoutVerified bool          `json:"checkout_verified"`
	ActiveJobID      string        `json:"active_job_id,omitempty"`
	BlockReason      *Diagnostic   `json:"block_reason,omitempty"`
}

type SingleJobStatus struct {
	SchemaVersion int       `json:"schema_version"`
	Job           JobStatus `json:"job"`
}

// JobStatus always has exactly one of Phase and Outcome. The CLI emits UTC
// timestamps and elapsed times in seconds, with a fractional part when useful.
type JobStatus struct {
	JobLabels
	ID               string            `json:"id"`
	ControlToken     string            `json:"control_token,omitempty"`
	RecheckToken     string            `json:"recheck_token,omitempty"`
	Isolated         bool              `json:"isolated,omitempty"`
	Sequence         uint64            `json:"sequence"`
	Phase            JobPhase          `json:"phase,omitempty"`
	Outcome          JobOutcome        `json:"outcome,omitempty"`
	Commit           string            `json:"commit"`
	Branch           string            `json:"branch"`
	SourcePath       string            `json:"source_path"`
	SourceMode       SourceMode        `json:"source_mode,omitempty"`
	WorkingDir       string            `json:"working_dir,omitempty"` // Relative to SourcePath, omitted at the root.
	Argv             []string          `json:"argv"`
	AdmittedAt       time.Time         `json:"admitted_at"`
	ClaimedAt        *time.Time        `json:"claimed_at,omitempty"`
	StartedAt        *time.Time        `json:"started_at,omitempty"`
	ExitedAt         *time.Time        `json:"exited_at,omitempty"`
	FinishedAt       *time.Time        `json:"finished_at,omitempty"`
	LastOutputAt     *time.Time        `json:"last_output_at,omitempty"`
	QueueSeconds     float64           `json:"queue_seconds"`
	RunSeconds       *float64          `json:"run_seconds,omitempty"`
	ExitCode         *int              `json:"exit_code,omitempty"`
	Diagnostic       *Diagnostic       `json:"diagnostic,omitempty"`
	AssetDiagnostics []AssetDiagnostic `json:"asset_diagnostics,omitempty"`
}
