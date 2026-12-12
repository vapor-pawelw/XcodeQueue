package model

import (
	"strconv"
	"time"
)

// StatusSchemaVersion applies to public CLI status JSON, independently of the
// version used by the state store.
const (
	StatusSchemaVersion     = 1
	PoolStatusSchemaVersion = 2
)

// JobReference formats a durable admission sequence for CLI clients.
func JobReference(sequence uint64) string {
	return "job-" + strconv.FormatUint(sequence, 10)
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

type QueueStatus struct {
	GuardedAbort  bool                `json:"guarded_abort,omitempty"`
	SchemaVersion int                 `json:"schema_version"`
	Paused        bool                `json:"paused"`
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
	ID               string            `json:"id"`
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
