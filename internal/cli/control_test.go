package cli

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

func TestControlsLogsAndWait(t *testing.T) {
	f := newFixture(t)
	f.mustRun(t, "init", "--use-main-worktree")
	active := strings.TrimSpace(f.mustRun(t, "run", "--", "build"))
	waiting := strings.TrimSpace(f.mustRun(t, "run", "--", "test"))
	before, err := f.state.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	activeID, waitingID := before.Jobs[0].ID, before.Jobs[1].ID
	claim, err := f.state.Claim(t.Context(), "lease", time.Now())
	if err != nil || claim.Job == nil || claim.Job.ID != activeID {
		t.Fatalf("claim: %+v, %v", claim, err)
	}

	output := f.mustRun(t, "pause", "--abort")
	if output != "Queue paused. Cancellation requested for "+active+".\n" {
		t.Fatalf("pause output %q", output)
	}
	snap, err := f.state.Snapshot(t.Context())
	if err != nil || !snap.Paused || snap.Active == nil || snap.Active.JobID != activeID ||
		snap.Jobs[0].CancelRequestedAt == nil || snap.Jobs[1].CancelRequestedAt != nil ||
		snap.Jobs[1].Phase != model.PhaseQueued {
		t.Fatalf("abort-and-pause intent: %+v, %v", snap, err)
	}
	workerCalls := f.worker.activations.Load()
	if out := f.mustRun(t, "doctor", "--json"); !strings.Contains(out, `"active_job_id":"`+active+`"`) {
		t.Fatalf("active job doctor: %s", out)
	}

	f.cli.logs = fakeLogs(func(_ context.Context, log ports.LogLocation, lines int) ([]byte, error) {
		if log.StateDir != f.state.Dir() || log.JobID != activeID || lines != 2 {
			t.Fatalf("tail location %+v, lines %d", log, lines)
		}
		return []byte("first\npartial"), nil
	})
	for _, reference := range []string{active, activeID} {
		got := invoke(t.Context(), f.cli, f.cwd, "logs", reference, "--tail", "2")
		if got.code != 0 || got.stdout != "first\npartial" || got.stderr != "" {
			t.Fatalf("tail %s: %+v", reference, got)
		}
	}
	f.cli.logs = fakeLogs(func(_ context.Context, _ ports.LogLocation, _ int) ([]byte, error) {
		return nil, ports.ErrLogUnavailable
	})
	got := invoke(t.Context(), f.cli, f.cwd, "logs", activeID)
	if got.code != 1 || got.stdout != "" || !strings.Contains(got.stderr, "xq status "+active) {
		t.Fatalf("unavailable log: %+v", got)
	}

	got = invoke(t.Context(), f.cli, f.cwd, "wait", waiting, "--timeout=500ms")
	if got.code != 124 || got.stdout != "" || !strings.Contains(got.stderr, "Timed out waiting for job "+waiting) {
		t.Fatalf("timed client wait: %+v", got)
	}
	snap, err = f.state.Snapshot(t.Context())
	if err != nil || snap.Jobs[1].Phase != model.PhaseQueued || snap.Jobs[1].CancelRequestedAt != nil {
		t.Fatalf("client wait altered the job: %+v, %v", snap, err)
	}

	if out := f.mustRun(t, "cancel", waitingID); out != "Job "+waiting+" cancelled.\n" {
		t.Fatalf("cancel legacy reference: %s", out)
	}
	checkPin(t, f.cwd, waitingID, "")
	got = invoke(t.Context(), f.cli, f.cwd, "wait", waiting)
	if got.code != 1 || !strings.Contains(got.stdout, "Job "+waiting+" cancelled") ||
		!strings.Contains(got.stdout, "Builder healthy") || got.stderr != "" {
		t.Fatalf("waiting for cancelled job: %+v", got)
	}

	_, err = f.state.Finalize(t.Context(), "lease", ports.Completion{
		Outcome:    model.OutcomeFailed,
		FinishedAt: time.Now(),
		Safety: ports.SafetyResult{
			BlockReason: &model.Diagnostic{Code: "unsafe_restore", Message: "Original checkout is unavailable."},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.mustRun(t, "cancel", active) // Already terminal, with recovery evidence.
	checkPin(t, f.cwd, activeID, git(t, f.cwd, "rev-parse", "HEAD"))
	got = invoke(t.Context(), f.cli, f.cwd, "wait", active)
	if got.code != 1 || !strings.Contains(got.stdout, "Job "+active+" cancelled") || !strings.Contains(got.stdout, "Builder blocked") {
		t.Fatalf("blocked builder with cancelled job: %+v", got)
	}
	got = invoke(t.Context(), f.cli, f.cwd, "doctor", "--json")
	if got.code != 1 || !strings.Contains(got.stdout, `"code":"unsafe_restore"`) ||
		!strings.Contains(got.stderr, "xq recover") {
		t.Fatalf("blocked builder doctor: %+v", got)
	}
	if f.worker.activations.Load() != workerCalls || f.worker.recoveries.Load() != 0 {
		t.Fatal("inspection, wait, pause or cancel contacted the worker")
	}

	f.worker.recoverErr = ports.ErrRecoveryUnsafe
	got = invoke(t.Context(), f.cli, f.cwd, "recover")
	if got.code != 1 || got.stdout != "" || !strings.Contains(got.stderr, ports.ErrRecoveryUnsafe.Error()) {
		t.Fatalf("refused recovery: %+v", got)
	}
	f.worker.recoverErr = nil
	f.mustRun(t, "recover")
	if f.worker.recoveries.Load() != 2 {
		t.Fatal("recover did not delegate to the worker")
	}
	f.worker.activateErr = ports.ErrWorkerUnavailable
	got = invoke(t.Context(), f.cli, f.cwd, "resume")
	snap, err = f.state.Snapshot(t.Context())
	if got.code != 1 || !strings.Contains(got.stderr, "Worker activation failed") || err != nil ||
		snap.Paused || snap.Block == nil || f.worker.activations.Load() != workerCalls+1 {
		t.Fatalf("resume: %+v, snapshot %+v, error %v", got, snap, err)
	}
	got = invoke(t.Context(), f.cli, f.cwd, "cancel", "missing")
	if got.code != 1 || got.stdout != "" || !strings.Contains(got.stderr, "Run xq status") {
		t.Fatalf("refused cancellation: %+v", got)
	}
}

type pauseStore struct {
	ports.Store
	pause func(context.Context, bool, time.Time) (string, error)
}

func (s pauseStore) Pause(ctx context.Context, abort bool, now time.Time) (string, error) {
	return s.pause(ctx, abort, now)
}

func TestPauseAbortReportsJobAdmittedDuringCommand(t *testing.T) {
	f := newFixture(t)
	f.mustRun(t, "init", "--use-main-worktree")
	const id = "opaque-new-job"
	f.cli.candidateID = func() string { return id }
	f.cli.openStore = func(string) (ports.Store, error) {
		return pauseStore{Store: f.state, pause: func(ctx context.Context, abort bool, _ time.Time) (string, error) {
			f.mustRun(t, "run", "--", "build")
			now := time.Now()
			if claim, err := f.state.Claim(ctx, "lease", now); err != nil || claim.Job == nil || claim.Job.ID != id {
				t.Fatalf("claim: %+v, %v", claim, err)
			}
			return f.state.Pause(ctx, abort, now)
		}}, nil
	}

	if out := f.mustRun(t, "pause", "--abort"); out != "Queue paused. Cancellation requested for job-1.\n" {
		t.Fatalf("pause output: %s", out)
	}
}

func TestGuardedAbortRejectsHandoffBeforeStoreMutation(t *testing.T) {
	f := newFixture(t)
	f.mustRun(t, "init", "--use-main-worktree")
	active := strings.TrimSpace(f.mustRun(t, "run", "--", "build"))
	waiting := strings.TrimSpace(f.mustRun(t, "run", "--", "test"))
	now := time.Now()
	claim, err := f.state.Claim(t.Context(), "lease-a", now)
	if err != nil || claim.Job == nil || model.JobReference(claim.Job.Sequence) != active {
		t.Fatalf("claim A: %+v, %v", claim, err)
	}

	// Move the lease after the CLI has looked up the requested job in its
	// snapshot and before the store's pause transaction starts.
	f.cli.now = func() time.Time {
		_, err := f.state.Finalize(t.Context(), "lease-a", ports.Completion{
			Outcome: model.OutcomeFailed, FinishedAt: now,
			Safety: ports.SafetyResult{CheckoutVerified: true},
		})
		if err != nil {
			t.Fatal(err)
		}
		claim, err := f.state.Claim(t.Context(), "lease-b", now)
		if err != nil || claim.Job == nil || model.JobReference(claim.Job.Sequence) != waiting {
			t.Fatalf("claim B: %+v, %v", claim, err)
		}
		return now
	}
	out := invoke(t.Context(), f.cli, f.cwd, "pause", "--abort", "--if-active", active)
	snap, err := f.state.Snapshot(t.Context())
	if out.code != 1 || out.stdout != "" || !strings.Contains(out.stderr, "active job changed") ||
		err != nil || snap.Paused || model.ActiveJobReference(snap) != waiting ||
		snap.Jobs[0].CancelRequestedAt != nil || snap.Jobs[1].CancelRequestedAt != nil {
		t.Fatalf("guarded pause: %+v, snapshot %+v, error %v", out, snap, err)
	}
}

func TestGuardedCancelRejectsClaimAfterLookup(t *testing.T) {
	f := newFixture(t)
	f.mustRun(t, "init", "--use-main-worktree")
	target := strings.TrimSpace(f.mustRun(t, "run", "--", "build"))
	f.mustRun(t, "run", "--", "test")
	var claimed model.Job
	// Dispatch after the CLI resolves the public reference but before the
	// cancellation transaction. Checking only the CLI snapshot would lose.
	f.cli.now = func() time.Time {
		now := time.Now()
		claim, err := f.state.Claim(t.Context(), "lease", now)
		if err != nil || claim.Job == nil || model.JobReference(claim.Job.Sequence) != target {
			t.Fatalf("claim: %+v, %v", claim, err)
		}
		claimed = *claim.Job
		return now
	}
	out := invoke(t.Context(), f.cli, f.cwd, "cancel", target, "--if-queued")
	f.cli.now = time.Now
	snap, err := f.state.Snapshot(t.Context())
	want := "xq cancel: " + target + " is no longer queued. No cancellation was sent. Check xq status " + target + "\n"
	if out.code != 1 || out.stdout != "" || out.stderr != want || err != nil || snap.Paused ||
		model.ActiveJobReference(snap) != target || snap.Jobs[0].CancelRequestedAt != nil ||
		snap.Jobs[1].Phase != model.PhaseQueued {
		t.Fatalf("guarded cancel: %+v, snapshot %+v, error %v", out, snap, err)
	}
	checkPin(t, f.cwd, claimed.ID, claimed.Request.Source.Commit)

	// A waiting job can still be cancelled using its original opaque ID.
	waiting := snap.Jobs[1]
	if got := f.mustRun(t, "cancel", "--if-queued", waiting.ID); got != "Job job-2 cancelled.\n" {
		t.Fatalf("guarded cancel: %s", got)
	}
	checkPin(t, f.cwd, waiting.ID, "")
	if got := f.mustRun(t, "cancel", target); got != "Cancellation requested for "+target+".\n" {
		t.Fatalf("plain cancel: %s", got)
	}
}

func TestGuardedCancelDoesNotUnpinAlreadyCancelledJob(t *testing.T) {
	f := newFixture(t)
	f.mustRun(t, "init", "--use-main-worktree")
	f.cli.candidateID = func() string { return "opaque-id" }
	ref := strings.TrimSpace(f.mustRun(t, "run", "--", "test"))
	// Another caller cancelled the waiting job but hasn't released its pin.
	job, err := f.state.Cancel(t.Context(), "opaque-id", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	out := invoke(t.Context(), f.cli, f.cwd, "cancel", ref, "--if-queued")
	if out.code != 1 || out.stdout != "" || !strings.Contains(out.stderr, "no longer queued") {
		t.Fatalf("terminal job: %+v", out)
	}
	checkPin(t, f.cwd, job.ID, job.Request.Source.Commit)
}

func TestControlTokenBindsQueueEvenWithIdenticalJobIDsAndAdmissionTimes(t *testing.T) {
	now := time.Now().UTC()
	const stored = "opaque-fixed"
	prepare := func(f fixture) string {
		f.cli.candidateID = func() string { return stored }
		f.cli.now = func() time.Time { return now }
		f.mustRun(t, "init", "--use-main-worktree")
		f.mustRun(t, "run", "--", "build")
		var status model.QueueStatus
		if err := json.Unmarshal([]byte(f.mustRun(t, "status", "--json")), &status); err != nil {
			t.Fatal(err)
		}
		job := status.Jobs[0]
		if job.ID != "job-1" || job.ControlToken == "" || strings.Contains(job.ControlToken, stored) {
			t.Fatalf("expected an opaque control token for job-1: %+v", job)
		}
		return job.ControlToken
	}
	a, b := newFixture(t), newFixture(t)
	tokenA, tokenB := prepare(a), prepare(b)
	if tokenA == tokenB {
		t.Fatal("two repositories share a control token")
	}
	refuse := func(args ...string) {
		t.Helper()
		before, err := b.state.Snapshot(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		out := invoke(t.Context(), b.cli, b.cwd, args...)
		after, err := b.state.Snapshot(t.Context())
		if out.code != 1 || out.stdout != "" || !strings.Contains(out.stderr, "queue or job changed") ||
			err != nil || !reflect.DeepEqual(before, after) {
			t.Fatalf("redirected control: %+v, snapshot %+v, error %v", out, after, err)
		}
		checkPin(t, b.cwd, stored, before.Jobs[0].Request.Source.Commit)
	}
	refuse("cancel", "job-1", "--if-queued", "--if-job", tokenA)
	a.mustRun(t, "cancel", "--if-job", tokenA, stored, "--if-queued")
	checkPin(t, a.cwd, stored, "")
	if claim, err := b.state.Claim(t.Context(), "lease", now); err != nil || claim.Job == nil {
		t.Fatalf("claim: %+v, %v", claim, err)
	}
	var status model.SingleJobStatus
	if err := json.Unmarshal([]byte(b.mustRun(t, "status", "job-1", "--json")), &status); err != nil ||
		status.Job.ControlToken != tokenB {
		t.Fatalf("token changed on dispatch: %+v, %v", status.Job, err)
	}
	refuse("cancel", "job-1", "--if-job", tokenA)
	refuse("pause", "--abort", "--if-active", "job-1", "--if-job", tokenA)
	b.mustRun(t, "pause", "--abort", "--if-active", "job-1", "--if-job", tokenB)
	after, err := b.state.Snapshot(t.Context())
	if err != nil || !after.Paused || after.Jobs[0].CancelRequestedAt == nil {
		t.Fatalf("matching abort: %+v, %v", after, err)
	}
}

func TestWaitTimeoutReportsNumberForLegacyID(t *testing.T) {
	const id = "opaque-waiting-job"
	snapshot := model.QueueSnapshot{Jobs: []model.Job{{ID: id, Sequence: 5, Phase: model.PhaseQueued}}}
	cli := New(statusRepository{}, func(string) (ports.Store, error) {
		return statusStore{snapshot: snapshot}, nil
	}, nil, nil)
	got := invoke(t.Context(), cli, ".", "wait", id, "--timeout=80ms")
	if got.code != 124 || got.stdout != "" || !strings.Contains(got.stderr, "Timed out waiting for job job-5") ||
		!strings.Contains(got.stderr, "xq status job-5") {
		t.Fatalf("timed client wait with legacy ID: %+v", got)
	}
}

func TestInvalidUsage(t *testing.T) {
	cli := New(nil, nil, nil, nil) // Parsing should precede any port use.
	for _, args := range [][]string{
		{}, {"unknown"}, {"run", "build"}, {"run", "--"}, {"run", "--", ""},
		{"run", "--run-timeout=-1s", "--", "build"}, {"status", "a", "b"},
		{"wait", "a", "--timeout", "0s"}, {"wait"}, {"logs", "a", "--tail", "0"},
		{"cancel"}, {"pause", "a"}, {"resume", "--abort"}, {"doctor", "a"}, {"recover", "a"},
		{"cancel", "--if-queued"}, {"cancel", "job-1", "--if-queued", "job-2"}, {"pause", "--if-queued"},
		{"pause", "--if-active", "job-1"}, {"pause", "--abort", "--if-active="},
		{"cancel", "job-1", "--if-job="}, {"cancel", "job-1", "--if-job", "a", "--if-job", "b"},
		{"pause", "--abort", "--if-job", "token"}, {"pause", "--abort", "--if-active", "job-1", "--if-job="},
	} {
		got := invoke(t.Context(), cli, ".", args...)
		if got.code != 2 || got.stdout != "" || got.stderr == "" {
			t.Errorf("%v: %+v", args, got)
		}
	}
	got := invoke(t.Context(), cli, ".", "--help")
	if got.code != 0 || !strings.Contains(got.stdout, "xq run") || got.stderr != "" {
		t.Fatalf("help: %+v", got)
	}
}

func TestWaitUsesTerminalOutcomeRatherThanBuilderHealth(t *testing.T) {
	f := newFixture(t)
	f.mustRun(t, "init", "--use-main-worktree")
	success := strings.TrimSpace(f.mustRun(t, "run", "--", "build"))
	expiring := strings.TrimSpace(f.mustRun(t, "run", "--wait-timeout", "1ns", "--", "test"))
	claim, err := f.state.Claim(t.Context(), "lease", time.Now())
	if err != nil || claim.Job == nil || claim.Job.Sequence != 1 ||
		len(claim.Expired) != 1 || claim.Expired[0].Sequence != 2 {
		t.Fatalf("claim: %+v, %v", claim, err)
	}
	_, err = f.state.Finalize(t.Context(), "lease", ports.Completion{
		Outcome:    model.OutcomeSucceeded,
		FinishedAt: time.Now(),
		Safety: ports.SafetyResult{
			BlockReason: &model.Diagnostic{Code: "unsafe_restore", Message: "Checkout could not be restored."},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := invoke(t.Context(), f.cli, f.cwd, "wait", success)
	if got.code != 0 || !strings.Contains(got.stdout, "succeeded") || !strings.Contains(got.stdout, "Builder blocked") {
		t.Fatalf("successful job with blocked builder: %+v", got)
	}
	got = invoke(t.Context(), f.cli, f.cwd, "wait", expiring)
	if got.code != 1 || !strings.Contains(got.stdout, "timed_out") {
		t.Fatalf("queued job timeout: %+v", got)
	}
}

func TestRecoveryActivatesPendingDispatch(t *testing.T) {
	f := newFixture(t)
	f.mustRun(t, "init", "--use-main-worktree")
	f.mustRun(t, "run", "--", "build")
	f.mustRun(t, "recover")
	if f.worker.recoveries.Load() != 1 || f.worker.activations.Load() != 2 {
		t.Fatal("recover did not arrange dispatch for queued work")
	}
	f.mustRun(t, "pause")
	f.mustRun(t, "recover")
	if f.worker.recoveries.Load() != 2 || f.worker.activations.Load() != 2 {
		t.Fatal("recover arranged dispatch for a paused queue")
	}
}

// resumeStore makes a concurrent change visible only after Resume commits.
type resumeStore struct {
	statusStore
	after model.QueueSnapshot
}

func (s *resumeStore) Resume(context.Context) error {
	s.snapshot = s.after
	return nil
}

func TestResumeUsesCurrentQueueState(t *testing.T) {
	idle := model.QueueSnapshot{CheckoutVerified: true}
	queued := model.QueueSnapshot{CheckoutVerified: true, Jobs: []model.Job{{ID: "a", Phase: model.PhaseQueued}}}
	done := model.QueueSnapshot{CheckoutVerified: true, Jobs: []model.Job{{ID: "a", Outcome: model.OutcomeCancelled}}}
	pausedAgain := model.QueueSnapshot{Paused: true, CheckoutVerified: true, Jobs: []model.Job{{
		ID: "a", Phase: model.PhaseQueued, Request: model.JobRequest{WaitTimeout: time.Minute},
	}}}
	free := model.BuilderSlot{CheckoutVerified: true}
	busy := model.BuilderSlot{Active: &model.ActiveLease{JobID: "a"}}
	blocked := model.BuilderSlot{Block: &model.BuilderBlock{Token: "blocked"}}
	for _, test := range []struct {
		name        string
		before      model.QueueSnapshot
		after       model.QueueSnapshot
		activations int32
	}{
		{"empty", idle, idle, 0},
		{"admitted during resume", idle, queued, 1},
		{"last job cancelled during resume", queued, done, 0},
		{"still waiting", queued, queued, 1},
		{"paused again with a deadline", idle, pausedAgain, 1},
		{"maintenance", idle, model.QueueSnapshot{CheckoutVerified: true, Maintenance: &model.MaintenanceLease{}}, 1},
		{"idle pool", idle, model.QueueSnapshot{Slots: []model.BuilderSlot{free, free}}, 0},
		{"second slot active", idle, model.QueueSnapshot{Slots: []model.BuilderSlot{free, busy},
			Jobs: []model.Job{{ID: "a", Phase: model.PhaseStaging}}}, 1},
		{"second slot blocked", idle, model.QueueSnapshot{Slots: []model.BuilderSlot{free, blocked}}, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.before.Paused = true
			store := &resumeStore{statusStore{snapshot: test.before}, test.after}
			worker := &fakeWorker{}
			cli := New(statusRepository{}, func(string) (ports.Store, error) { return store, nil }, worker, nil)
			got := invoke(t.Context(), cli, ".", "resume")
			if got.code != 0 || got.stdout != "Queue resumed.\n" || got.stderr != "" ||
				store.snapshot.Paused != test.after.Paused || worker.activations.Load() != test.activations {
				t.Fatalf("resume: %+v, paused %t, activations %d, want %d", got, store.snapshot.Paused,
					worker.activations.Load(), test.activations)
			}
		})
	}
}

func TestResumeRechecksRegistrationBeforeActivation(t *testing.T) {
	store := &resumeStore{}
	store.snapshot.Paused = true
	store.after.Registration.Repository.ID = "other"
	worker := &fakeWorker{}
	cli := New(statusRepository{}, func(string) (ports.Store, error) { return store, nil }, worker, nil)
	got := invoke(t.Context(), cli, ".", "resume")
	if got.code != 1 || got.stdout != "" || !strings.Contains(got.stderr, "queue was resumed") ||
		!strings.Contains(got.stderr, ports.ErrRegistrationConflict.Error()) || worker.activations.Load() != 0 {
		t.Fatalf("resume after registration changed: %+v, activations %d", got, worker.activations.Load())
	}
}

func TestRejectInvalidDispatchGuards(t *testing.T) {
	for _, args := range [][]string{
		{"pause", "--if-queue="}, {"resume", "--if-queue", ""},
		{"pause", "--if-queue", "a", "--if-queue", "b"},
		{"resume", "--if-queue", "a", "--if-queue", "a"},
		{"pause", "--if-queue", "a", "--abort"},
		{"cancel", "job-1", "--if-queue", "a"},
		{"recheck"}, {"recheck", "job-1"}, {"recheck", "--if-block", "a"},
		{"recheck", "--if-block", "a", "job-1", "--if-block", "b"},
		{"recheck", "job-1", "--if-block="}, {"recheck", "job-1", "--if-block", "a", "job-2"},
		{"recover", "--if-block", "a"}, {"recheck", "job-1", "--force"},
		{"recover", "--bazel-output-base", "/tmp/b"},
		{"recover", "--bazel-search-root", "/tmp/b"},
		{"recheck", "job-1", "--bazel-search-root", "/tmp/b"},
		{"recheck", "job-1", "--if-block", "a", "--bazel-search-root", "relative"},
		{"recheck", "job-1", "--if-block", "a", "--bazel-search-root", "/"},
		{"recheck", "job-1", "--if-block", "a", "--bazel-search-root", "/tmp/a", "--bazel-output-base", "/tmp/b"},
		{"recheck", "job-1", "--bazel-output-base", "/tmp/b"},
		{"recheck", "job-1", "--if-block", "a", "--bazel-output-base", "relative"},
		{"recheck", "job-1", "--if-block", "a", "--bazel-output-base", "/"},
		{"recheck", "job-1", "--if-block", "a", "--bazel-output-base=/tmp/a", "--bazel-output-base=/tmp/b"},
	} {
		if _, err := parse(args); err == nil {
			t.Fatalf("accepted invalid dispatch guard: %q", args)
		}
	}
}
