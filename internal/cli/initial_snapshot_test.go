package cli

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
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
	path     string
	snapshot model.QueueSnapshot
	err      error
	reads    int
}

func (s *inspectionStore) StatePath() string { return s.path }

func newInspectionStore(t *testing.T) *inspectionStore {
	t.Helper()
	s := &inspectionStore{path: filepath.Join(t.TempDir(), "state.json")}
	writeFile(t, s.path, "revision")
	return s
}

func (s *inspectionStore) Snapshot(context.Context) (model.QueueSnapshot, error) {
	s.reads++
	snapshot := s.snapshot
	snapshot.Slots = slices.Clone(snapshot.Slots)
	return snapshot, s.err
}

func TestOneInitialSnapshotPerCommand(t *testing.T) {
	repo := &inspectionRepository{}
	state := newInspectionStore(t)
	state.snapshot.Jobs = []model.Job{{ID: "done", Sequence: 1, Outcome: model.OutcomeSucceeded}}
	worker := &inspectionWorker{verify: func(int) error { return nil }}
	cli := New(repo, func(string) (ports.Store, error) { return state, nil }, worker,
		fakeLogs(func(context.Context, ports.LogLocation, int) ([]byte, error) { return []byte("done"), nil }))
	for _, mode := range []string{"single", "pool"} {
		wantChecks := 1
		if mode == "pool" {
			state.snapshot.Slots = []model.BuilderSlot{{CheckoutVerified: true}, {CheckoutVerified: true}}
			wantChecks = 0
		}
		for _, args := range [][]string{
			{"status"}, {"status", "--json"}, {"status", "--json", "--history-limit", "1"}, {"status", "job-1", "--json"},
			{"doctor", "--json"}, {"logs", "job-1"}, {"wait", "job-1"},
		} {
			wantChecks := wantChecks
			if args[0] == "logs" || (len(args) > 1 && args[0] == "status" && args[1] == "job-1") {
				wantChecks = 0
			}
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
		{name: "missing", code: "state_missing", stateErr: ports.ErrStateMissing, wantReads: 1},
		{name: "corrupt", code: "invalid_state", stateErr: ports.ErrInvalidState, wantReads: 1},
		{name: "mismatched state", code: "state_unavailable", stored: changed, wantReads: 1},
		{name: "changed registration", code: "checkout_unverified", verified: changed, wantReads: 1, wantChecks: 1},
		{name: "invalid builder", code: "checkout_unverified", verifyErr: broken, wantReads: 1, wantChecks: 1},
		{name: "invalid builder and missing state", code: "state_missing", stateErr: ports.ErrStateMissing, verifyErr: broken, wantReads: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			repo := &inspectionRepository{readErr: test.readErr, verifyErr: test.verifyErr}
			repo.reg = test.verified
			state := newInspectionStore(t)
			state.err = test.stateErr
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
