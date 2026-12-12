package cli

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

func TestStatusHistoryLimitKeepsNonterminalJobsInAdmissionOrder(t *testing.T) {
	for _, mode := range []string{"single", "pool"} {
		t.Run(mode, func(t *testing.T) {
			// A later admission can finish first. The limit follows admission
			// order even when the oldest cancelled job finished most recently.
			early, late := time.Unix(100, 0), time.Unix(200, 0)
			snapshot := model.QueueSnapshot{
				Registration: model.Registration{Builder: model.Builder{Mode: model.BuilderDedicated}},
				Paused:       true,
				Active:       &model.ActiveLease{JobID: "busy"},
				Jobs: []model.Job{
					{ID: "old", Sequence: 1, Outcome: model.OutcomeSucceeded, FinishedAt: &early},
					{ID: "failed", Sequence: 2, Outcome: model.OutcomeFailed, FinishedAt: &early},
					{ID: "busy", Sequence: 4, Phase: model.PhaseRunning},
					{ID: "cancelled", Sequence: 5, Outcome: model.OutcomeCancelled, FinishedAt: &late},
					{ID: "next", Sequence: 6, Phase: model.PhaseQueued},
					{ID: "expired", Sequence: 7, Outcome: model.OutcomeTimedOut, FinishedAt: &early},
					{ID: "waiting", Sequence: 8, Phase: model.PhaseQueued},
					{ID: "last", Sequence: 9, Outcome: model.OutcomeCancelled, FinishedAt: &early},
				},
			}
			if mode == "pool" {
				snapshot.Slots = []model.BuilderSlot{
					{Active: &model.ActiveLease{JobID: "next"}},
					{Active: snapshot.Active},
				}
				snapshot.Active = nil
				snapshot.Jobs[2].Request.Isolated = true
				snapshot.Jobs[4].Request.Isolated = true
				snapshot.Jobs[4].Phase = model.PhaseRestoring
			}
			cli := New(statusRepository{reg: snapshot.Registration}, func(string) (ports.Store, error) {
				return statusStore{snapshot: snapshot}, nil
			}, nil, nil)
			all := []uint64{1, 2, 4, 5, 6, 7, 8, 9}
			for _, test := range []struct {
				args    []string
				want    []uint64
				omitted int
			}{
				{[]string{"status", "--history-limit", "0", "--json"}, []uint64{4, 6, 8}, 5},
				{[]string{"status", "--json", "--history-limit=2"}, []uint64{4, 6, 7, 8, 9}, 3},
				{[]string{"status", "--history-limit=5", "--json"}, all, 0},
				{[]string{"status", "--history-limit", "1000000", "--json"}, all, 0},
				{[]string{"status", "--json"}, all, 0},
			} {
				got := invoke(t.Context(), cli, ".", test.args...)
				var status model.QueueStatus
				if got.code != 0 || got.stderr != "" || json.Unmarshal([]byte(got.stdout), &status) != nil {
					t.Fatalf("%v: %+v", test.args, got)
				}
				var sequences []uint64
				for _, job := range status.Jobs {
					sequences = append(sequences, job.Sequence)
				}
				if !slices.Equal(sequences, test.want) || status.OmittedHistory != test.omitted ||
					strings.Contains(got.stdout, `"omitted_history"`) != (test.omitted > 0) {
					t.Fatalf("%v: got sequences %v and %d omitted, want %v and %d", test.args, sequences, status.OmittedHistory, test.want, test.omitted)
				}
				if !status.Paused || status.ReadyToEdit || !status.GuardedAbort {
					t.Fatalf("%v: queue flags changed: %s", test.args, got.stdout)
				}
				if mode == "pool" {
					if status.SchemaVersion != 2 || !slices.Equal(status.ActiveJobIDs, []string{"job-6", "job-4"}) ||
						len(status.Builders) != 2 || status.Builders[0].ActiveJobID != "job-6" || status.Builders[1].ActiveJobID != "job-4" {
						t.Fatalf("%v: pool status: %s", test.args, got.stdout)
					}
				} else if status.SchemaVersion != 1 || status.ActiveJobID != "job-4" {
					t.Fatalf("%v: single-builder status: %s", test.args, got.stdout)
				}
			}
			text := invoke(t.Context(), cli, ".", "status", "--history-limit", "1")
			if text.code != 0 || !strings.Contains(text.stdout, "Completed jobs omitted: 4") ||
				!strings.Contains(text.stdout, "Job job-4 running") || !strings.Contains(text.stdout, "Job job-8 queued") ||
				!strings.Contains(text.stdout, "Job job-9 cancelled") || strings.Contains(text.stdout, "Job job-7 ") {
				t.Fatalf("limited queue status: %+v", text)
			}
		})
	}
}

func TestStatusHistoryLimitOnlyChangesOutput(t *testing.T) {
	f := newFixture(t)
	f.mustRun(t, "init", "--use-main-worktree")
	ref := strings.TrimSpace(f.mustRun(t, "run", "--", "build"))
	f.mustRun(t, "cancel", ref)
	before := f.mustRun(t, "status", "--json")
	if got := f.mustRun(t, "status", "--history-limit", "0"); !strings.Contains(got, "Completed jobs omitted: 1") ||
		strings.Contains(got, ref) || strings.Contains(got, "No jobs.") {
		t.Fatalf("all history omitted: %s", got)
	}
	if got := f.mustRun(t, "status", "--history-limit=0", "--json"); !strings.Contains(got, `"omitted_history":1`) ||
		!strings.Contains(got, `"jobs":[]`) {
		t.Fatalf("all history omitted: %s", got)
	}
	if got := f.mustRun(t, "status", "--json"); got != before {
		t.Fatalf("full history changed from %s to %s", before, got)
	}
	if got := f.mustRun(t, "status", ref, "--json"); !strings.Contains(got, `"outcome":"cancelled"`) {
		t.Fatalf("individual job status: %s", got)
	}
}

func TestStatusHistoryLimitUsage(t *testing.T) {
	cli := New(nil, nil, nil, nil) // Reject invalid usage before discovery.
	for _, args := range [][]string{
		{"status", "--history-limit"}, {"status", "--history-limit="},
		{"status", "--history-limit", "-1"}, {"status", "--history-limit=1.5"},
		{"status", "--history-limit=abc"}, {"status", "--history-limit=18446744073709551616"},
		{"status", "job-1", "--history-limit", "0"}, {"status", "--json", "--history-limit=2", "opaque"},
		{"doctor", "--history-limit", "1"},
	} {
		got := invoke(t.Context(), cli, ".", args...)
		if got.code != 2 || got.stdout != "" || !strings.Contains(got.stderr, "history-limit") {
			t.Errorf("%v: %+v", args, got)
		}
	}
}
