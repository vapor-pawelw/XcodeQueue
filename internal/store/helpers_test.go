package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

var t0 = time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)

const (
	commitA = "0123456789abcdef0123456789abcdef01234567"
	commitB = "abcdef0123456789abcdef0123456789abcdef01"
	commitC = "fedcba9876543210fedcba9876543210fedcba98"
)

func at(seconds int) time.Time { return t0.Add(time.Duration(seconds) * time.Second) }

func registration(stateDir string, mode model.BuilderMode) model.Registration {
	builder := "/Users/example/.local/share/xcodequeue/builders/example-repo"
	if mode == model.BuilderMain {
		builder = "/Users/example/repos/app"
	}
	return model.Registration{
		Repository: model.Repository{
			ID:           "example-repo",
			GitCommonDir: "/Users/example/repos/app/.git",
			MainWorktree: "/Users/example/repos/app",
			StateDir:     stateDir,
		},
		Builder: model.Builder{Mode: mode, Path: builder},
	}
}

func request(argv ...string) model.JobRequest {
	return model.JobRequest{
		Source: model.Source{
			Worktree:   "/Users/example/worktrees/queue",
			WorkingDir: ".",
			Commit:     commitA,
			Branch:     "feature/queue",
		},
		Argv: append([]string{"xcodebuild"}, argv...),
	}
}

func newStoreAt(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// newStore initializes a fresh queue in a temporary state directory.
func newStore(t *testing.T, mode model.BuilderMode) *Store {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "state")
	s := newStoreAt(t, dir)
	if err := s.Initialize(context.Background(), registration(dir, mode)); err != nil {
		t.Fatal(err)
	}
	return s
}

func mustEnqueue(t *testing.T, s *Store, id string, req model.JobRequest, now time.Time) model.Job {
	t.Helper()
	adm, err := s.Enqueue(context.Background(), id, req, now)
	if err != nil {
		t.Fatalf("enqueue %s: %v", id, err)
	}
	return adm.Job
}

func mustClaim(t *testing.T, s *Store, token string, now time.Time) model.Job {
	t.Helper()
	res, err := s.Claim(context.Background(), token, now)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if res.Job == nil {
		t.Fatal("claim returned no job")
	}
	return *res.Job
}

func mustSnapshot(t *testing.T, s *Store) model.QueueSnapshot {
	t.Helper()
	snap, err := s.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	return snap
}

func jobByID(t *testing.T, snap model.QueueSnapshot, id string) model.Job {
	t.Helper()
	for _, j := range snap.Jobs {
		if j.ID == id {
			return j
		}
	}
	t.Fatalf("job %s not in snapshot", id)
	return model.Job{}
}

func verified() SafetyResult { return SafetyResult{CheckoutVerified: true} }

func blocked(code string) SafetyResult {
	return SafetyResult{BlockReason: &model.Diagnostic{Code: code, Message: "Restoration could not be verified."}}
}

func stoppedResult(exit int) model.ProcessResult {
	return model.ProcessResult{ExitCode: &exit, Activity: model.ActivityStopped}
}

func wantErr(t *testing.T, err, target error) {
	t.Helper()
	if !errors.Is(err, target) {
		t.Fatalf("got error %v, want %v", err, target)
	}
}

func token(prefix string, i int) string { return fmt.Sprintf("%s-%d", prefix, i) }

var _ ports.Store = (*Store)(nil)
