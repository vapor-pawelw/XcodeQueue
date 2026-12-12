package cli

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// Commit a real state change while the caller is verifying a single builder.
// The original fixture remains available to a second client without the hook.
type registrationHook struct {
	ports.Repository
	ports.PoolRepository
	change func()
}

func (r registrationHook) Registration(ctx context.Context, repo model.Repository) (model.Registration, error) {
	r.change()
	return r.Repository.Registration(ctx, repo)
}

func duringVerification(f fixture, change func()) *CLI {
	client := *f.cli
	client.repository = registrationHook{client.repository, client.repository.(ports.PoolRepository), change}
	return &client
}

func TestInitialSnapshotRefreshesAfterBuilderVerification(t *testing.T) {
	f := newFixture(t)
	f.mustRun(t, "init")
	f.mustRun(t, "pause")
	f.mustRun(t, "run", "--", "build")
	ctx := t.Context()
	for _, args := range [][]string{{"status", "--json"}, {"status", "--history-limit=0", "--json"}, {"doctor", "--json"}} {
		cli := duringVerification(f, func() {
			if err := f.state.Resume(ctx); err != nil {
				t.Fatal(err)
			}
			if claim, err := f.state.Claim(ctx, "lease", time.Now()); err != nil || claim.Job == nil {
				t.Fatalf("claim: %+v, %v", claim, err)
			}
		})
		got := invoke(ctx, cli, f.cwd, args...)
		if got.code != 0 || !strings.Contains(got.stdout, `"paused":false`) ||
			!strings.Contains(got.stdout, `"ready_to_edit":false`) || !strings.Contains(got.stdout, `"active_job_id":"job-1"`) {
			t.Fatalf("%v returned pre-claim state: %+v", args, got)
		}
		if _, err := f.state.Requeue(ctx, "lease", model.Diagnostic{Code: "retry"}, time.Now()); err != nil {
			t.Fatal(err)
		}
		f.mustRun(t, "pause")
	}
	cli := duringVerification(f, func() {
		if err := f.state.AcquireMaintenance(ctx, model.MaintenanceLease{Token: "maintenance"}); err != nil {
			t.Fatal(err)
		}
	})
	got := invoke(ctx, cli, f.cwd, "doctor", "--json")
	if got.code != 0 || !strings.Contains(got.stdout, `"maintenance_active":true`) || !strings.Contains(got.stdout, `"ready_to_edit":false`) {
		t.Fatalf("maintenance lease missed: %+v", got)
	}
}

func TestInitialSnapshotSeesUpgradeCompletedDuringVerification(t *testing.T) {
	f := newFixture(t)
	f.mustRun(t, "init")
	args := []string{"run", "--snapshot", "--request-id", "retry", "--", "build"}
	var first string
	cli := duringVerification(f, func() { first = f.mustRun(t, args...) })
	// Only the first client can perform the upgrade. A replay must recognize
	// that the new format is already present before attempting another one.
	cli.worker = struct{ ports.Worker }{f.worker}
	got := invoke(t.Context(), cli, f.cwd, args...)
	if got.code != 0 || first != "job-1\n" || got.stdout != first {
		t.Fatalf("first %q, replay %+v", first, got)
	}
}

type inspectionWorker struct {
	fakeWorker
	verify func(int) error
}

func (w *inspectionWorker) VerifyPoolSlot(_ context.Context, _ model.Registration, i int) error {
	return w.verify(i)
}

func TestInitialSnapshotRefreshesAfterPoolVerification(t *testing.T) {
	for _, args := range [][]string{{"status", "--history-limit=0", "--json"}, {"doctor", "--json"}} {
		state := newInspectionStore(t)
		state.snapshot = model.QueueSnapshot{
			Paused: true, Slots: []model.BuilderSlot{{CheckoutVerified: true}, {CheckoutVerified: true}},
			Jobs: []model.Job{{ID: "pending", Sequence: 1, Phase: model.PhaseQueued}},
		}
		var checks [2]int
		worker := &inspectionWorker{verify: func(i int) error {
			checks[i]++
			if i != 0 {
				return nil
			}
			state.snapshot = model.QueueSnapshot{
				Slots: []model.BuilderSlot{{Active: &model.ActiveLease{JobID: "pending"}}, {CheckoutVerified: true}},
				Jobs:  []model.Job{{ID: "pending", Sequence: 1, Phase: model.PhaseStaging}},
			}
			// A replacement with the same size and timestamp must invalidate
			// the initial snapshot. The check on the now-busy slot is stale too.
			info, err := os.Stat(state.path)
			if err != nil {
				t.Fatal(err)
			}
			next := state.path + ".new"
			writeFile(t, next, "revision")
			if err := os.Chtimes(next, info.ModTime(), info.ModTime()); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(next, state.path); err != nil {
				t.Fatal(err)
			}
			return errors.New("slot became busy")
		}}
		cli := New(&inspectionRepository{}, func(string) (ports.Store, error) { return state, nil }, worker, nil)
		got := invoke(t.Context(), cli, ".", args...)
		if got.code != 0 || state.reads != 2 || checks != [2]int{1, 1} || strings.Contains(got.stdout, "slot_unverified") ||
			!strings.Contains(got.stdout, `"active_job_ids":["job-1"]`) || !strings.Contains(got.stdout, `"paused":false`) ||
			!strings.Contains(got.stdout, `"ready_to_edit":false`) {
			t.Fatalf("%v: reads=%d, checks=%v, result=%+v", args, state.reads, checks, got)
		}
	}
}

func TestInitialSnapshotChecksNewlyIdlePoolSlot(t *testing.T) {
	// With no file identity the CLI must refresh after each set of checks.
	// Slot zero becomes idle while the second slot is being inspected.
	idle := model.BuilderSlot{CheckoutVerified: true}
	state := &inspectionStore{snapshot: model.QueueSnapshot{
		Paused: true, Slots: []model.BuilderSlot{{Active: &model.ActiveLease{JobID: "busy"}}, idle},
		Jobs: []model.Job{{ID: "busy", Sequence: 1, Phase: model.PhaseRestoring}},
	}}
	var checks [2]int
	worker := &inspectionWorker{verify: func(i int) error {
		checks[i]++
		if i == 1 {
			state.snapshot.Slots = []model.BuilderSlot{idle, idle}
			state.snapshot.Jobs = []model.Job{{ID: "busy", Sequence: 1, Outcome: model.OutcomeSucceeded}}
			return nil
		}
		return errors.New("builder moved")
	}}
	cli := New(&inspectionRepository{}, func(string) (ports.Store, error) { return state, nil }, worker, nil)
	got := invoke(t.Context(), cli, ".", "status", "--json")
	if got.code != 0 || state.reads != 3 || checks != [2]int{1, 1} || !strings.Contains(got.stdout, "builder moved") ||
		!strings.Contains(got.stdout, `"ready_to_edit":false`) || strings.Contains(got.stdout, "active_job_ids") {
		t.Fatalf("reads=%d, checks=%v, result=%+v", state.reads, checks, got)
	}
}

type recoveryHook struct {
	fakeWorker
	change func()
}

func (w *recoveryHook) Recover(context.Context, model.Registration) error {
	w.change()
	return nil
}

func TestRecoverRechecksDispatchAfterWorkerChecks(t *testing.T) {
	state := newInspectionStore(t)
	worker := &recoveryHook{change: func() {
		state.snapshot.Jobs = []model.Job{{ID: "late", Sequence: 1, Phase: model.PhaseQueued}}
	}}
	cli := New(&inspectionRepository{}, func(string) (ports.Store, error) { return state, nil }, worker, nil)
	if got := invoke(t.Context(), cli, ".", "recover"); got.code != 0 || worker.activations.Load() != 1 {
		t.Fatalf("admission during recovery missed: %+v", got)
	}
	worker.change = func() { state.snapshot.Paused = true }
	if got := invoke(t.Context(), cli, ".", "recover"); got.code != 0 || worker.activations.Load() != 1 {
		t.Fatalf("pause during recovery missed: %+v", got)
	}
	worker.change = func() { state.snapshot.Registration.Repository.ID = "other" }
	if got := invoke(t.Context(), cli, ".", "recover"); got.code != 1 || worker.activations.Load() != 1 ||
		!strings.Contains(got.stderr, ports.ErrRegistrationConflict.Error()) {
		t.Fatalf("changed registration during recovery missed: %+v", got)
	}
}
