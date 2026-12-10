package model_test

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"xcodequeue/internal/model"
)

func TestQueueStatusFixtures(t *testing.T) {
	tests := []struct {
		name      string
		mode      model.BuilderMode
		health    model.BuilderHealth
		paused    bool
		ready     bool
		active    string
		jobStatus string
	}{
		{"active", model.BuilderDedicated, model.BuilderHealthy, false, false, "job-01", "running"},
		{"idle", model.BuilderDedicated, model.BuilderHealthy, false, false, "", "succeeded"},
		{"paused", model.BuilderMain, model.BuilderHealthy, true, true, "", "queued"},
		{"stopping", model.BuilderMain, model.BuilderHealthy, true, false, "job-01", "stopping"},
		{"blocked", model.BuilderMain, model.BuilderBlocked, true, false, "", "cancelled"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got model.QueueStatus
			roundTrip(t, tt.name+".json", &got)
			if got.SchemaVersion != model.StatusSchemaVersion || got.Builder.Mode != tt.mode ||
				got.Builder.Health != tt.health || got.Paused != tt.paused ||
				got.ReadyToEdit != tt.ready || got.ActiveJobID != tt.active {
				t.Fatalf("unexpected queue state: %+v", got)
			}
			if (got.Builder.BlockReason != nil) != (tt.health == model.BuilderBlocked) {
				t.Fatal("only a blocked builder should have a block reason")
			}
			if len(got.Jobs) == 0 || string(got.Jobs[0].Phase)+string(got.Jobs[0].Outcome) != tt.jobStatus {
				t.Fatalf("unexpected jobs: %+v", got.Jobs)
			}
			var lastSequence uint64
			for _, job := range got.Jobs {
				if job.Sequence <= lastSequence || (job.Phase == "") == (job.Outcome == "") {
					t.Fatalf("expected ascending sequence and phase or outcome: %+v", job)
				}
				lastSequence = job.Sequence
				for _, timestamp := range []*time.Time{
					&job.AdmittedAt, job.ClaimedAt, job.StartedAt,
					job.ExitedAt, job.FinishedAt, job.LastOutputAt,
				} {
					if timestamp != nil && (timestamp.IsZero() || timestamp.Location() != time.UTC) {
						t.Fatalf("expected a UTC timestamp, got %s", timestamp)
					}
				}
			}
			if tt.name == "paused" {
				job := got.Jobs[0]
				if job.ClaimedAt != nil || job.StartedAt != nil || job.ExitedAt != nil ||
					job.FinishedAt != nil || job.LastOutputAt != nil || job.RunSeconds != nil ||
					job.ExitCode != nil {
					t.Fatalf("queued job should omit unavailable values: %+v", job)
				}
			}
			if tt.name == "idle" && (got.Jobs[0].ExitCode == nil || *got.Jobs[0].ExitCode != 0) {
				t.Fatal("successful exit code zero must be present")
			}
		})
	}
}

func TestSingleJobStatusFixture(t *testing.T) {
	var got model.SingleJobStatus
	roundTrip(t, "job.json", &got)
	if got.SchemaVersion != model.StatusSchemaVersion || got.Job.Outcome != model.OutcomeFailed ||
		got.Job.ExitCode != nil || len(got.Job.AssetDiagnostics) != 1 ||
		len(got.Job.AssetDiagnostics[0].ObjectID) != 64 {
		t.Fatalf("unexpected pre-launch failure: %+v", got)
	}
}

func TestInstallManifestFixture(t *testing.T) {
	var got model.InstallManifest
	roundTrip(t, "install-manifest.json", &got)
	if got.SchemaVersion != model.InstallManifestSchemaVersion ||
		got.Target != model.InstallClaude || got.SkillDestination == "" ||
		len(got.Files) != 1 || !got.Files[0].Executable || len(got.ConfigEdits) != 1 {
		t.Fatalf("unexpected manifest: %+v", got)
	}
	edit := got.ConfigEdits[0]
	if edit.Format != model.ConfigJSON || edit.Action != model.ConfigAppend ||
		len(edit.Key) != 2 || len(edit.Match) == 0 {
		t.Fatalf("unexpected config edit: %+v", edit)
	}
}

func roundTrip(t *testing.T, name string, into any) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "contracts", name))
	if err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		t.Fatalf("expected end of fixture, got %v", err)
	}
	encoded, err := json.Marshal(into)
	if err != nil {
		t.Fatalf("encode fixture: %v", err)
	}
	var want, got any
	if err := json.Unmarshal(raw, &want); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(encoded, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("fixture changed during round trip\nwant: %s\n got: %s", raw, encoded)
	}
}
