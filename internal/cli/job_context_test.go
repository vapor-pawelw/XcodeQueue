package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

func TestJobContextInStatusAndWait(t *testing.T) {
	ordinary := model.Job{
		ID: "job-Ab1", Sequence: 7, Outcome: model.OutcomeSucceeded,
		Request: model.JobRequest{
			Source: model.Source{Worktree: "/repo", WorkingDir: "App/Tests", Commit: "abc123"},
			Argv:   []string{"build"},
		},
	}
	captured := ordinary
	captured.ID, captured.Sequence = "job-Cd2", 8
	captured.Request.SourceMode = model.SourceSnapshot
	captured.Request.Isolated = true
	captured.Request.Source.Worktree = "/repo\nlinked"
	captured.Request.Source.WorkingDir = "Team App/Test\u2028Plan"
	snapshot := model.QueueSnapshot{
		Slots: make([]model.BuilderSlot, model.PoolSize),
		Jobs:  []model.Job{ordinary, captured},
	}
	cli := New(statusRepository{}, func(string) (ports.Store, error) {
		return statusStore{snapshot: snapshot}, nil
	}, nil, nil)
	run := func(args ...string) string {
		t.Helper()
		got := invoke(t.Context(), cli, ".", args...)
		if got.code != 0 || got.stderr != "" {
			t.Fatalf("%v: %+v", args, got)
		}
		return got.stdout
	}

	var queue model.QueueStatus
	if err := json.Unmarshal([]byte(run("status", "--json")), &queue); err != nil {
		t.Fatal(err)
	}
	if queue.SchemaVersion != 2 || len(queue.Jobs) != 2 || queue.Jobs[0].SourceMode != "" ||
		queue.Jobs[0].WorkingDir != "App/Tests" || queue.Jobs[0].Isolated {
		t.Fatalf("ordinary job in pool: %+v", queue)
	}
	var single model.SingleJobStatus
	if err := json.Unmarshal([]byte(run("status", captured.ID, "--json")), &single); err != nil {
		t.Fatal(err)
	}
	if single.SchemaVersion != 1 {
		t.Fatalf("unexpected job status version %d", single.SchemaVersion)
	}
	for _, job := range []model.JobStatus{single.Job, queue.Jobs[1]} {
		if job.ID != "job-8" || job.SourceMode != model.SourceSnapshot || !job.Isolated ||
			job.SourcePath != captured.Request.Source.Worktree || job.WorkingDir != captured.Request.Source.WorkingDir {
			t.Fatalf("missing source context: %+v", job)
		}
	}

	for _, text := range []string{run("status"), run("status", "job-8"), run("wait", captured.ID)} {
		if strings.Count(text, "(snapshot commit abc123)") != 1 ||
			!strings.Contains(text, "Source: \"/repo\\nlinked\"") ||
			!strings.Contains(text, "Working directory: \"Team App/Test\\u2028Plan\"") {
			t.Fatalf("unexpected plain job status:\n%s", text)
		}
	}
	if text := run("wait", "job-7"); !strings.Contains(text, "(commit abc123)") || strings.Contains(text, "snapshot") {
		t.Fatalf("ordinary job mislabelled:\n%s", text)
	}
}
