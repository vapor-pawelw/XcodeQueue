package ports

import (
	"context"

	"xcodequeue/internal/model"
)

// BazelReport is a point-in-time observation, never clearance to restore
// the checkout. All values are fixed classifications, counts or public job
// numbers. Do not embed the job, registration, command or server data here.
type BazelReport struct {
	SchemaVersion  int              `json:"schema_version"`
	Job            string           `json:"job"`
	Slot           string           `json:"slot"`
	Platform       string           `json:"platform"`
	Block          string           `json:"block"`
	AtExit         string           `json:"at_exit"`
	LogSurvivors   []string         `json:"log_survivors,omitempty"`
	Observation    string           `json:"observation"`
	ClientRecorded bool             `json:"bazel_client_recorded"`
	LaunchMatches  bool             `json:"launch_matches"`
	GroupMembers   int              `json:"group_members"`
	Marked         int              `json:"marked"`
	Unknown        int              `json:"unknown"`
	Candidates     []BazelCandidate `json:"candidates,omitempty"`
	Omitted        int              `json:"omitted,omitempty"`
	OutputBase     string           `json:"output_base,omitempty"`
	IdleProbe      string           `json:"idle_probe,omitempty"`
}

// ProbeIdle is an explicit request to contact already verified live servers.
// The zero value and the retired-server path are always passive.
type BazelDiagnosticOptions struct {
	OutputBase string
	ProbeIdle  bool
}

// DiagnosticStore reads an immutable revision without creating lock files.
type DiagnosticStore interface {
	DiagnosticSnapshot(context.Context) (model.QueueSnapshot, error)
}

type BazelCandidate struct {
	Source      string `json:"source"`
	Kind        string `json:"kind"`
	Started     string `json:"started"`
	ServerChild bool   `json:"server_child,omitempty"`
	WorkerFlag  bool   `json:"persistent_worker_flag,omitempty"`
	Check       string `json:"check"`
}

// Only the runner selects the builder and serializes an optional live probe.
// The supervisor must never restore a checkout or update queue evidence.
type BazelDiagnostics interface {
	DiagnoseBazel(context.Context, model.QueueSnapshot, model.Job, BazelDiagnosticOptions) (BazelReport, error)
}

type BazelObserver interface {
	ObserveBazel(context.Context, ProcessSpec, model.ProcessIdentity, string, BazelDiagnosticOptions) BazelReport
}
