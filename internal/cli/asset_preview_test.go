package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"xcodequeue/internal/model"
)

func TestQueueStatusPreviewsLegacyAssetsWithoutChangingJob(t *testing.T) {
	assets := make([]model.AssetDiagnostic, 2000)
	for i := range assets {
		assets[i] = model.AssetDiagnostic{
			Path: fmt.Sprintf("Vendor/asset-%04d.bin", i), ObjectID: fmt.Sprintf("%064x", i),
			Diagnostic: model.Diagnostic{Code: "missing_lfs_object", Message: "Missing."},
		}
	}
	original := model.Diagnostic{Code: "assets_missing", Message: "Missing objects.", Hint: "Run git lfs fetch."}
	now := time.Now().UTC()
	snapshot := model.QueueSnapshot{Jobs: []model.Job{
		{ID: "legacy", Sequence: 9, Outcome: model.OutcomeFailed, Diagnostic: &original, AssetDiagnostics: assets},
		{ID: "cancelled", Sequence: 10, Outcome: model.OutcomeCancelled, AssetDiagnostics: assets},
		{ID: "small", Sequence: 11, Outcome: model.OutcomeFailed, Diagnostic: &original, AssetDiagnostics: assets[:2]},
	}}
	var aggregate bytes.Buffer
	if err := (queue{}).writeStatus(&aggregate, snapshot, nil, true, nil, now); err != nil {
		t.Fatal(err)
	}
	var report model.QueueStatus
	if err := json.Unmarshal(aggregate.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Jobs) != 3 || aggregate.Len() > 32<<10 {
		t.Fatalf("got %d jobs in %d bytes", len(report.Jobs), aggregate.Len())
	}
	for _, entry := range report.Jobs[:2] {
		if !slices.Equal(entry.AssetDiagnostics, assets[:16]) || entry.Diagnostic == nil ||
			!strings.Contains(entry.Diagnostic.Message, "16 of 2000") ||
			!strings.Contains(entry.Diagnostic.Hint, "xq status "+entry.ID+" --json") {
			t.Fatalf("missing preview or retrieval guidance for %s", entry.ID)
		}
	}
	if report.Jobs[0].Diagnostic.Code != original.Code || !strings.Contains(report.Jobs[0].Diagnostic.Hint, "git lfs fetch") ||
		*report.Jobs[2].Diagnostic != original || !slices.Equal(report.Jobs[2].AssetDiagnostics, assets[:2]) {
		t.Fatal("original remediation or small output was lost")
	}
	var single bytes.Buffer
	if err := (queue{}).writeStatus(&single, snapshot, &snapshot.Jobs[0], true, nil, now); err != nil {
		t.Fatal(err)
	}
	var full model.SingleJobStatus
	if err := json.Unmarshal(single.Bytes(), &full); err != nil {
		t.Fatal(err)
	}
	if original.Message != "Missing objects." || original.Hint != "Run git lfs fetch." || snapshot.Jobs[1].Diagnostic != nil ||
		!slices.Equal(full.Job.AssetDiagnostics, assets) || *full.Job.Diagnostic != original {
		t.Fatal("queue preview changed the original snapshot or individual job report")
	}
}

func TestQueueStatusBoundsLegacyAssetErrorsWithoutRecords(t *testing.T) {
	// Older workers could join a per-path error into a single multi-megabyte
	// message. There are no structured records to sample in this case.
	message := strings.Repeat("x", 4095) + strings.Repeat("ź", 128<<10)
	const hint = "Check permissions and try again."
	for _, code := range []string{"asset_check_failed", "asset_config_invalid", "assets_missing"} {
		t.Run(code, func(t *testing.T) {
			original := model.Diagnostic{Code: code, Message: message, Hint: hint}
			snapshot := model.QueueSnapshot{Jobs: []model.Job{
				{ID: "legacy", Sequence: 9, Outcome: model.OutcomeFailed, Diagnostic: &original},
			}}
			var aggregate, single bytes.Buffer
			now := time.Now().UTC()
			if err := (queue{}).writeStatus(&aggregate, snapshot, nil, true, nil, now); err != nil {
				t.Fatal(err)
			}
			if aggregate.Len() > 8<<10 {
				t.Fatalf("unbounded aggregate message (%d bytes)", aggregate.Len())
			}
			var report model.QueueStatus
			if err := json.Unmarshal(aggregate.Bytes(), &report); err != nil {
				t.Fatal(err)
			}
			d := report.Jobs[0].Diagnostic
			if d == nil || d.Code != code || !strings.Contains(d.Message, "shortened") ||
				strings.ContainsRune(d.Message, '\uFFFD') || !strings.Contains(d.Hint, hint) ||
				!strings.Contains(d.Hint, "xq status job-9 --json") {
				t.Fatal("aggregate view must give a valid preview, remediation and full-report command")
			}
			if err := (queue{}).writeStatus(&single, snapshot, &snapshot.Jobs[0], true, nil, now); err != nil {
				t.Fatal(err)
			}
			var individual model.SingleJobStatus
			if err := json.Unmarshal(single.Bytes(), &individual); err != nil {
				t.Fatal(err)
			}
			if original.Message != message || original.Hint != hint || individual.Job.Diagnostic == nil || *individual.Job.Diagnostic != original {
				t.Fatal("aggregate preview changed stored or individual information")
			}
		})
	}
}
