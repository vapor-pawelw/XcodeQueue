package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"xcodequeue/internal/checkoutlock"
	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

type statusRepository struct {
	ports.Repository
	reg model.Registration
}

func (r statusRepository) Discover(context.Context, string) (model.Location, error) {
	return model.Location{Repository: r.reg.Repository}, nil
}

func (r statusRepository) Registration(context.Context, model.Repository) (model.Registration, error) {
	return r.reg, nil
}

func (statusRepository) CheckIdleLock(context.Context, model.QueueSnapshot, int) error {
	return nil
}

type statusStore struct {
	ports.Store
	snapshot model.QueueSnapshot
}

func (s statusStore) Snapshot(context.Context) (model.QueueSnapshot, error) {
	return s.snapshot, nil
}

func TestStatusJSONContracts(t *testing.T) {
	for _, test := range []struct {
		fixture string
		now     string
	}{
		{"idle", "10:10:00Z"},
		{"paused", "10:00:30Z"},
		{"active", "10:00:20.5Z"},
		{"stopping", "10:00:30Z"},
		{"blocked", "10:10:00Z"},
		{"job", "10:10:00Z"},
	} {
		t.Run(test.fixture, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "contracts", test.fixture+".json"))
			if err != nil {
				t.Fatal(err)
			}
			reg := model.Registration{
				Repository: model.Repository{ID: "example-repo", StateDir: "/fixture/state"},
			}
			var want model.QueueStatus
			args := []string{"status", "--json"}
			if test.fixture == "job" {
				var single model.SingleJobStatus
				if err := json.Unmarshal(data, &single); err != nil {
					t.Fatal(err)
				}
				want.Jobs = []model.JobStatus{single.Job}
				args = []string{"status", single.Job.ID, "--json"}
			} else if err := json.Unmarshal(data, &want); err != nil {
				t.Fatal(err)
			}
			reg.Builder = model.Builder{Mode: want.Builder.Mode, Path: want.Builder.Path}
			snapshot := model.QueueSnapshot{
				Registration:     reg,
				Paused:           want.Paused,
				CheckoutVerified: want.ActiveJobID == "" && want.Builder.BlockReason == nil,
			}
			if want.ActiveJobID != "" {
				snapshot.Active = &model.ActiveLease{JobID: "legacy-" + want.ActiveJobID}
			}
			if want.Builder.BlockReason != nil {
				snapshot.Block = &model.BuilderBlock{Diagnostic: *want.Builder.BlockReason}
			}
			for _, job := range want.Jobs {
				snapshot.Jobs = append(snapshot.Jobs, fixtureJob(job))
			}
			cli := New(statusRepository{reg: reg}, func(string) (ports.Store, error) {
				return statusStore{snapshot: snapshot}, nil
			}, nil, nil)
			now, err := time.Parse(time.RFC3339Nano, "2026-01-15T"+test.now)
			if err != nil {
				t.Fatal(err)
			}
			cli.now = func() time.Time { return now }
			got := invoke(t.Context(), cli, ".", args...)
			if got.code != 0 || got.stderr != "" {
				t.Fatalf("status: %+v", got)
			}
			var wantJSON, gotJSON any
			if err := json.Unmarshal(data, &wantJSON); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(got.stdout), &gotJSON); err != nil {
				t.Fatal(err)
			}
			if test.fixture != "job" {
				wantJSON.(map[string]any)["queue_token"] = snapshot.DispatchToken()
				wantJSON.(map[string]any)["guarded_abort"] = true
				wantJSON.(map[string]any)["guarded_cancel"] = true
				for i, job := range snapshot.Jobs {
					if job.Outcome == "" {
						jobs := wantJSON.(map[string]any)["jobs"].([]any)
						jobs[i].(map[string]any)["control_token"] = job.ControlToken(reg.Repository)
					}
				}
			}
			if !reflect.DeepEqual(gotJSON, wantJSON) {
				t.Fatalf("status differs from %s.json:\n%s", test.fixture, got.stdout)
			}
		})
	}
}

func fixtureJob(status model.JobStatus) model.Job {
	zone := time.FixedZone("fixture-local-time", 3600)
	local := func(timestamp *time.Time) *time.Time {
		if timestamp == nil {
			return nil
		}
		converted := timestamp.In(zone)
		return &converted
	}
	return model.Job{
		ID:       "legacy-" + status.ID,
		Sequence: status.Sequence,
		Phase:    status.Phase,
		Outcome:  status.Outcome,
		Request: model.JobRequest{
			Source: model.Source{
				Worktree:   status.SourcePath,
				WorkingDir: ".",
				Commit:     status.Commit,
				Branch:     status.Branch,
			},
			Argv: status.Argv,
		},
		AdmittedAt:       status.AdmittedAt.In(zone),
		ClaimedAt:        local(status.ClaimedAt),
		StartedAt:        local(status.StartedAt),
		ExitedAt:         local(status.ExitedAt),
		FinishedAt:       local(status.FinishedAt),
		LastOutputAt:     local(status.LastOutputAt),
		ExitCode:         status.ExitCode,
		Diagnostic:       status.Diagnostic,
		AssetDiagnostics: status.AssetDiagnostics,
	}
}

func TestMaintenancePreventsReadyToEdit(t *testing.T) {
	snapshot := model.QueueSnapshot{
		CheckoutVerified: true,
		Paused:           true,
		Maintenance:      &model.MaintenanceLease{},
	}
	if snapshot.PausedAndIdle() {
		t.Fatal("builder reported ready to edit during maintenance")
	}
}

func TestDispatchAndBuilderEditingAreIndependent(t *testing.T) {
	free := model.BuilderSlot{CheckoutVerified: true}
	busy := model.BuilderSlot{Active: &model.ActiveLease{JobID: "busy"}}
	unavailable := model.BuilderSlot{Block: &model.BuilderBlock{}}
	held := model.BuilderSlot{Block: &model.BuilderBlock{Shared: true}}
	for _, tt := range []struct {
		name     string
		snapshot model.QueueSnapshot
		dispatch model.DispatchState
		edit     bool
	}{
		{"idle", model.QueueSnapshot{CheckoutVerified: true}, model.DispatchEnabled, false},
		{"busy", model.QueueSnapshot{Active: busy.Active}, model.DispatchEnabled, false},
		{"paused idle", model.QueueSnapshot{Paused: true, CheckoutVerified: true}, model.DispatchPaused, true},
		{"paused busy", model.QueueSnapshot{Paused: true, Active: busy.Active}, model.DispatchPaused, false},
		{"blocked", model.QueueSnapshot{Block: unavailable.Block}, model.DispatchBlocked, false},
		{"maintenance", model.QueueSnapshot{Paused: true, CheckoutVerified: true, Maintenance: &model.MaintenanceLease{}}, model.DispatchMaintenance, false},
		{"pool setup", model.QueueSnapshot{CheckoutVerified: true, Maintenance: &model.MaintenanceLease{PoolSetupLock: model.FileIdentity{Inode: 1}}}, model.DispatchMaintenance, false},
		{"pool shared hold", model.QueueSnapshot{Slots: []model.BuilderSlot{held, free}}, model.DispatchBlocked, false},
		{"pool blocked", model.QueueSnapshot{Slots: []model.BuilderSlot{unavailable, unavailable}}, model.DispatchBlocked, false},
		{"pool degraded", model.QueueSnapshot{Slots: []model.BuilderSlot{unavailable, free}}, model.DispatchEnabled, false},
		{"pool busy", model.QueueSnapshot{Slots: []model.BuilderSlot{busy, busy}}, model.DispatchEnabled, false},
		{"pool paused and degraded", model.QueueSnapshot{Paused: true, Slots: []model.BuilderSlot{free, unavailable}}, model.DispatchPaused, false},
		{"pool paused and blocked", model.QueueSnapshot{Paused: true, Slots: []model.BuilderSlot{free, held}}, model.DispatchBlocked, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			limit := 0
			status := toQueueStatus(tt.snapshot, &limit, nil)
			var doctor doctorReport
			doctor.record(tt.snapshot)
			if status.DispatchState != tt.dispatch || doctor.DispatchState != tt.dispatch ||
				status.ReadyToEdit != tt.edit || doctor.ReadyToEdit != tt.edit ||
				status.Paused != tt.snapshot.Paused || *doctor.Paused != tt.snapshot.Paused {
				t.Fatalf("status and doctor must distinguish dispatch, pause and manual edit clearance: %+v %+v", status, doctor)
			}
		})
	}
}

func TestUnknownQueueOmitsDispatchState(t *testing.T) {
	f := newFixture(t)
	got := invoke(t.Context(), f.cli, f.cwd, "doctor", "--json")
	if got.code == 0 || !json.Valid([]byte(got.stdout)) || strings.Contains(got.stdout, "dispatch_state") {
		t.Fatalf("cannot determine dispatch without a registered queue: %+v", got)
	}
}

func TestEditClearanceAfterConcurrentPause(t *testing.T) {
	f := newFixture(t)
	f.mustRun(t, "init")
	snapshot, err := f.state.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// Only the refreshed snapshot qualifies for edit clearance.
	cli := duringVerification(f, func() {
		f.mustRun(t, "pause")
		_, release, err := checkoutlock.Acquire(t.Context(), snapshot.Registration.PoolBuilder(0))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(release)
	})
	got := invoke(t.Context(), cli, f.cwd, "status", "--json")
	var q model.QueueStatus
	if got.code != 0 || json.Unmarshal([]byte(got.stdout), &q) != nil || !q.Paused ||
		q.ReadyToEdit || q.Builder.BlockReason == nil || q.Builder.BlockReason.Code != "checkout_activity_unverified" {
		t.Fatalf("missed lock after concurrent pause: %+v", got)
	}
}

func TestResolveJobRequiresCanonicalNumberOrExactStoredID(t *testing.T) {
	snapshot := model.QueueSnapshot{Jobs: []model.Job{
		{ID: "job-ABC", Sequence: 1},
		{ID: "job-01", Sequence: 2},
		{ID: "job-DEF", Sequence: 3},
	}}
	for reference, want := range map[string]uint64{
		"job-1": 1, "job-ABC": 1, "job-2": 2, "job-01": 2, "job-3": 3,
		"job-03": 0, "job-abc": 0, "job-AB": 0, "job-0": 0, "job-18446744073709551616": 0,
	} {
		var got uint64
		if job := resolveJob(snapshot, reference); job != nil {
			got = job.Sequence
		}
		if got != want {
			t.Errorf("resolve %q to sequence %d, want %d", reference, got, want)
		}
	}
}
