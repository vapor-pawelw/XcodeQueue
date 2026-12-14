package store

import (
	"errors"
	"os"
	"strings"
	"testing"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

func TestLabelPagesFollowAdmissionButStayOutOfWorkerState(t *testing.T) {
	s := newStore(t, model.BuilderDedicated)
	req := request("test")
	req.RequestID = "stable"
	original := model.JobLabels{Title: "Verify offline cart", BranchLabel: "Cart recovery", Description: "Check the restore after reconnect."}
	req.Labels = original
	first := mustEnqueue(t, s, "first", req, at(1))
	req.Labels.Title = "Retry renamed"
	retry, err := s.Enqueue(t.Context(), "retry", req, at(2))
	if err != nil || retry.Created || retry.Job.ID != first.ID {
		t.Fatalf("replayed as a new job: %+v, %v", retry, err)
	}
	req.Argv = append(req.Argv, "new")
	if _, err := s.Enqueue(t.Context(), "other", req, at(3)); !errors.Is(err, ports.ErrRequestConflict) {
		t.Fatalf("changed argv: %v", err)
	}
	second := mustEnqueue(t, s, "second", request(), at(4))
	state, err := os.ReadFile(s.StatePath())
	if err != nil || strings.Contains(string(state), original.Title) {
		t.Fatalf("changed the worker format: %v", err)
	}
	info, err := os.Stat(s.labelPath(1))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("label permissions: %v, %v", info, err)
	}
	reader := newStoreAt(t, s.Dir()).JobLabelReader()
	if reader(&first) != original || reader(&second) != (model.JobLabels{}) {
		t.Fatal("wrong labels after reopening state")
	}
	changed := first
	changed.ID = "another"
	if reader(&changed) != (model.JobLabels{}) {
		t.Fatal("label crossed job identities")
	}
	changed = first
	changed.AdmittedAt = at(2)
	if reader(&changed) != (model.JobLabels{}) {
		t.Fatal("label crossed admission times")
	}
}

func TestLabelPagesAreBoundedAndIndependent(t *testing.T) {
	s := newStore(t, model.BuilderDedicated)
	first, last, next := model.Job{ID: "first", Sequence: 1}, model.Job{ID: "last", Sequence: jobsPerLabelPage}, model.Job{ID: "next", Sequence: jobsPerLabelPage + 1}
	for _, job := range []*model.Job{&first, &last, &next} {
		job.AdmittedAt = at(int(job.Sequence))
		job.Request.Labels = model.JobLabels{Title: job.ID}
		if err := s.saveJobLabels(job); err != nil {
			t.Fatal(err)
		}
	}
	reader := s.JobLabelReader()
	for _, job := range []*model.Job{&first, &last, &next, &last} {
		if reader(job).Title != job.ID {
			t.Fatalf("lost label across pages: %s", job.ID)
		}
	}
	if err := os.WriteFile(s.labelPath(1), []byte("truncated"), 0600); err != nil {
		t.Fatal(err)
	}
	reader = s.JobLabelReader()
	if reader(&first) != (model.JobLabels{}) || reader(&next).Title != "next" {
		t.Fatal("corrupt label page affected another page")
	}
}

func TestLabelsDoNotBlockOrdinaryQueueOperations(t *testing.T) {
	s := newStore(t, model.BuilderDedicated)
	before := mustSnapshot(t, s)
	req := request()
	req.Labels.Title = "line\nnext"
	if _, err := s.Enqueue(t.Context(), "invalid", req, at(1)); !errors.Is(err, ports.ErrInvalidTransition) {
		t.Fatalf("accepted invalid title: %v", err)
	}
	req.Labels.Title = "Rebuild"
	// A refused write before state publication must not expose a label.
	s.hooks.beforeReplace = func() error { return errors.New("injected") }
	if _, err := s.Enqueue(t.Context(), "failed", req, at(1)); err == nil {
		t.Fatal("expected write failure")
	}
	s.hooks.beforeReplace = nil
	if _, err := os.Stat(s.labelPath(1)); !os.IsNotExist(err) {
		t.Fatal("failed write left labels")
	}
	if err := os.Symlink(s.StatePath(), s.labelPath(1)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Enqueue(t.Context(), "symlink", req, at(1)); err == nil {
		t.Fatal("expected invalid label page refusal")
	}
	if len(mustSnapshot(t, s).Jobs) != len(before.Jobs) {
		t.Fatal("admitted on failed metadata write")
	}
	ordinary := mustEnqueue(t, s, "regular", request(), at(2))
	if ordinary.Sequence != 1 || s.JobLabelReader()(&ordinary) != (model.JobLabels{}) {
		t.Fatal("invalid label page affected normal jobs")
	}
	if got := mustClaim(t, s, "worker", at(3)); got.ID != ordinary.ID {
		t.Fatal("worker could not claim unlabeled job")
	}
}
