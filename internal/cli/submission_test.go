package cli

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

type enqueueStore struct {
	ports.Store
	enqueue func(context.Context, string, model.JobRequest, time.Time) (ports.Admission, error)
}

func (s enqueueStore) Enqueue(ctx context.Context, id string, req model.JobRequest, now time.Time) (ports.Admission, error) {
	return s.enqueue(ctx, id, req, now)
}

func TestAdmissionPreservesPotentiallyOwnedPins(t *testing.T) {
	for _, test := range []struct {
		name     string
		result   error
		admitted bool
		wantCode int
		wantPin  bool
	}{
		{name: "uncertain before observed admission", result: ports.ErrCommitUncertain, wantCode: 1, wantPin: true},
		{name: "uncertain with observed admission", result: ports.ErrCommitUncertain, admitted: true, wantCode: 1, wantPin: true},
		{name: "colliding admission", result: ports.ErrJobIDConflict, admitted: true, wantCode: 1, wantPin: true},
		{name: "replay hiding a collision", admitted: true, wantCode: 0, wantPin: true},
		{name: "known rejection", result: errors.New("write rejected"), wantCode: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newFixture(t)
			f.mustRun(t, "init", "--use-main-worktree")
			const originalID = "legacy-original"
			f.cli.candidateID = func() string { return originalID }
			original := strings.TrimSpace(f.mustRun(t, "run", "--request-id", "retry", "--", "build"))
			const candidate = "candidate"
			f.cli.candidateID = func() string { return candidate }
			f.cli.openStore = func(string) (ports.Store, error) {
				return enqueueStore{Store: f.state, enqueue: func(ctx context.Context, id string, req model.JobRequest, now time.Time) (ports.Admission, error) {
					if test.admitted {
						competing := req
						competing.RequestID = "competing"
						if _, err := f.state.Enqueue(ctx, id, competing, now); err != nil {
							t.Fatal(err)
						}
					}
					if test.result != nil {
						return ports.Admission{}, test.result
					}
					return f.state.Enqueue(ctx, id, req, now)
				}}, nil
			}
			got := invoke(t.Context(), f.cli, f.cwd, "run", "--request-id", "retry", "--", "build")
			if got.code != test.wantCode || (got.code == 0 && got.stdout != original+"\n") ||
				(got.code != 0 && (got.stdout != "" || !strings.Contains(got.stderr, test.result.Error()))) {
				t.Fatalf("run: %+v", got)
			}
			commit := git(t, f.cwd, "rev-parse", "HEAD")
			checkPin(t, f.cwd, originalID, commit)
			if !test.wantPin {
				commit = ""
			}
			checkPin(t, f.cwd, candidate, commit)
		})
	}
}

func TestSnapshotUncertainAdmissionCanBeReplayed(t *testing.T) {
	f := newFixture(t)
	f.mustRun(t, "init")
	writeFile(t, filepath.Join(f.cwd, "app", "README"), "snapshot input\n")
	const first, retry = "snapshot-first", "snapshot-retry"
	f.cli.candidateID = func() string { return first }
	f.cli.openStore = func(string) (ports.Store, error) {
		return enqueueStore{Store: f.state, enqueue: func(ctx context.Context, id string, req model.JobRequest, now time.Time) (ports.Admission, error) {
			if _, err := f.state.Enqueue(ctx, id, req, now); err != nil {
				t.Fatal(err)
			}
			return ports.Admission{}, ports.ErrCommitUncertain
		}}, nil
	}
	args := []string{"run", "--snapshot", "--request-id", "snapshot-uncertain", "--", "build"}
	got := invoke(t.Context(), f.cli, f.cwd, args...)
	if got.code != 1 || got.stdout != "" || !strings.Contains(got.stderr, "uncertain") ||
		!strings.Contains(got.stderr, "--request-id") {
		t.Fatalf("run: %+v", got)
	}
	commit := git(t, f.cwd, "rev-parse", "refs/xcodequeue/jobs/"+first)
	if source := git(t, f.cwd, "show", commit+":app/README"); source != "snapshot input" {
		t.Fatalf("uncertain pin points to %q", source)
	}
	f.cli.candidateID = func() string { return retry }
	f.cli.openStore = func(string) (ports.Store, error) { return f.state, nil }
	got = invoke(t.Context(), f.cli, f.cwd, args...)
	if got.code != 0 || got.stdout != "job-1\n" || !strings.Contains(got.stderr, "Selected commit "+commit) {
		t.Fatalf("run replay: %+v", got)
	}
	checkPin(t, f.cwd, first, commit)
	checkPin(t, f.cwd, retry, "")
}

func TestCandidateAlreadyInHistoryIsRejectedBeforePinning(t *testing.T) {
	f := newFixture(t)
	f.mustRun(t, "init", "--use-main-worktree")
	const id = "legacy-candidate"
	f.cli.candidateID = func() string { return id }
	reference := strings.TrimSpace(f.mustRun(t, "run", "--", "build"))
	f.mustRun(t, "cancel", reference)
	checkPin(t, f.cwd, id, "")
	got := invoke(t.Context(), f.cli, f.cwd, "run", "--", "another-program")
	if got.code != 1 || got.stdout != "" || !strings.Contains(got.stderr, ports.ErrJobIDConflict.Error()) {
		t.Fatalf("colliding candidate: %+v", got)
	}
	checkPin(t, f.cwd, id, "")
}
