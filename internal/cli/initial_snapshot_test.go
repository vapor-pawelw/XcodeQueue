package cli

import (
	"context"
	"errors"
	"strings"
	"testing"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// Like the executable's repository, separate registration discovery from
// worktree verification so these tests exercise the pool-aware path.
type inspectionRepository struct {
	statusRepository
	ports.PoolRepository
	readErr, verifyErr error
	verifications      int
}

func (r *inspectionRepository) ReadRegistration(context.Context, model.Repository) (model.Registration, error) {
	return model.Registration{}, r.readErr
}

func (r *inspectionRepository) Registration(context.Context, model.Repository) (model.Registration, error) {
	r.verifications++
	return r.reg, r.verifyErr
}

type inspectionStore struct {
	ports.Store
	snapshot model.QueueSnapshot
	err      error
	reads    int
}

func (s *inspectionStore) Snapshot(context.Context) (model.QueueSnapshot, error) {
	s.reads++
	return s.snapshot, s.err
}

func TestOneInitialSnapshotPerCommand(t *testing.T) {
	repo := &inspectionRepository{}
	state := &inspectionStore{}
	state.snapshot.Jobs = []model.Job{{ID: "done", Sequence: 1, Outcome: model.OutcomeSucceeded}}
	cli := New(repo, func(string) (ports.Store, error) { return state, nil }, nil,
		fakeLogs(func(context.Context, ports.LogLocation, int) ([]byte, error) { return []byte("done"), nil }))
	for _, mode := range []string{"single", "pool"} {
		wantChecks := 1
		if mode == "pool" {
			state.snapshot.Slots = make([]model.BuilderSlot, model.PoolSize)
			wantChecks = 0
		}
		for _, args := range [][]string{
			{"status"}, {"status", "--json", "--history-limit", "1"}, {"status", "job-1", "--json"},
			{"doctor", "--json"}, {"logs", "job-1"}, {"wait", "job-1"},
		} {
			state.reads, repo.verifications = 0, 0
			got := invoke(t.Context(), cli, ".", args...)
			if got.code != 0 || state.reads != 1 || repo.verifications != wantChecks {
				t.Errorf("%s %v: reads=%d, worktree checks=%d, result=%+v", mode, args, state.reads, repo.verifications, got)
			}
		}
	}
}

func TestInitialSnapshotDiagnostics(t *testing.T) {
	changed := model.Registration{Builder: model.Builder{Path: "/changed"}}
	broken := errors.New("builder unavailable")
	for _, test := range []struct {
		name, code            string
		readErr, stateErr     error
		verified, stored      model.Registration
		verifyErr             error
		wantReads, wantChecks int
	}{
		{name: "unregistered", code: "unregistered", readErr: ports.ErrUnregistered},
		{name: "missing", code: "state_missing", stateErr: ports.ErrStateMissing, wantReads: 1, wantChecks: 1},
		{name: "corrupt", code: "invalid_state", stateErr: ports.ErrInvalidState, wantReads: 1},
		{name: "mismatched state", code: "registration_unavailable", stored: changed, wantReads: 1},
		{name: "changed registration", code: "registration_unavailable", verified: changed, wantReads: 1, wantChecks: 1},
		{name: "invalid builder", code: "registration_unavailable", verifyErr: broken, wantReads: 1, wantChecks: 1},
		{name: "invalid builder and missing state", code: "registration_unavailable", stateErr: ports.ErrStateMissing, verifyErr: broken, wantReads: 1, wantChecks: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo := &inspectionRepository{readErr: test.readErr, verifyErr: test.verifyErr}
			repo.reg = test.verified
			state := &inspectionStore{err: test.stateErr}
			state.snapshot.Registration = test.stored
			cli := New(repo, func(string) (ports.Store, error) { return state, nil }, nil, nil)
			got := invoke(t.Context(), cli, ".", "doctor", "--json")
			if got.code != 1 || !strings.Contains(got.stdout, `"code":"`+test.code+`"`) ||
				state.reads != test.wantReads || repo.verifications != test.wantChecks {
				t.Fatalf("reads=%d, worktree checks=%d, result=%+v", state.reads, repo.verifications, got)
			}
		})
	}
}

func TestInitialSnapshotReadFailureAfterRegistration(t *testing.T) {
	// Repositories without pool support verify registration before opening
	// the store. A subsequent I/O error belongs to the state diagnostic.
	state := &inspectionStore{err: errors.New("cannot read queue")}
	cli := New(statusRepository{}, func(string) (ports.Store, error) { return state, nil }, nil, nil)
	got := invoke(t.Context(), cli, ".", "doctor", "--json")
	if got.code != 1 || !strings.Contains(got.stdout, `"code":"state_unavailable"`) || state.reads != 1 {
		t.Fatalf("reads=%d, result=%+v", state.reads, got)
	}
}
