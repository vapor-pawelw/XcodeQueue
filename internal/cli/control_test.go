package cli

import (
	"context"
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
	claim, err := f.state.Claim(t.Context(), "lease", time.Now())
	if err != nil || claim.Job == nil || claim.Job.ID != active {
		t.Fatalf("claim: %+v, %v", claim, err)
	}

	output := f.mustRun(t, "pause", "--abort")
	if !strings.Contains(output, active) {
		t.Fatalf("pause output %q", output)
	}
	snap, err := f.state.Snapshot(t.Context())
	if err != nil || !snap.Paused || snap.Active == nil || snap.Active.JobID != active ||
		snap.Jobs[0].CancelRequestedAt == nil || snap.Jobs[1].CancelRequestedAt != nil ||
		snap.Jobs[1].Phase != model.PhaseQueued {
		t.Fatalf("abort-and-pause intent: %+v, %v", snap, err)
	}
	workerCalls := f.worker.activations.Load()

	f.cli.logs = fakeLogs(func(_ context.Context, log ports.LogLocation, lines int) ([]byte, error) {
		if log.StateDir != f.state.Dir() || log.JobID != active || lines != 2 {
			t.Fatalf("tail location %+v, lines %d", log, lines)
		}
		return []byte("first\npartial"), nil
	})
	got := invoke(t.Context(), f.cli, f.cwd, "logs", active, "--tail", "2")
	if got.code != 0 || got.stdout != "first\npartial" || got.stderr != "" {
		t.Fatalf("tail: %+v", got)
	}
	f.cli.logs = fakeLogs(func(_ context.Context, _ ports.LogLocation, _ int) ([]byte, error) {
		return nil, ports.ErrLogUnavailable
	})
	got = invoke(t.Context(), f.cli, f.cwd, "logs", active)
	if got.code != 1 || got.stdout != "" || !strings.Contains(got.stderr, "xq status "+active) {
		t.Fatalf("unavailable log: %+v", got)
	}

	got = invoke(t.Context(), f.cli, f.cwd, "wait", waiting, "--timeout=80ms")
	if got.code != 124 || got.stdout != "" || !strings.Contains(got.stderr, "Timed out waiting") {
		t.Fatalf("timed client wait: %+v", got)
	}
	snap, err = f.state.Snapshot(t.Context())
	if err != nil || snap.Jobs[1].Phase != model.PhaseQueued || snap.Jobs[1].CancelRequestedAt != nil {
		t.Fatalf("client wait altered the job: %+v, %v", snap, err)
	}

	f.mustRun(t, "cancel", waiting)
	checkPin(t, f.cwd, waiting, "")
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
	checkPin(t, f.cwd, active, git(t, f.cwd, "rev-parse", "HEAD"))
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
	if got.code != 0 || !strings.Contains(got.stderr, "Worker activation failed") || err != nil ||
		snap.Paused || snap.Block == nil || f.worker.activations.Load() != workerCalls+1 {
		t.Fatalf("resume: %+v, snapshot %+v, error %v", got, snap, err)
	}
	got = invoke(t.Context(), f.cli, f.cwd, "cancel", "missing")
	if got.code != 1 || got.stdout != "" || !strings.Contains(got.stderr, "Run xq status") {
		t.Fatalf("refused cancellation: %+v", got)
	}
}

func TestInvalidUsage(t *testing.T) {
	cli := New(nil, nil, nil, nil) // Parsing should precede any port use.
	for _, args := range [][]string{
		{}, {"unknown"}, {"run", "build"}, {"run", "--"}, {"run", "--", ""},
		{"run", "--run-timeout=-1s", "--", "build"}, {"status", "a", "b"},
		{"wait", "a", "--timeout", "0s"}, {"wait"}, {"logs", "a", "--tail", "0"},
		{"cancel"}, {"pause", "a"}, {"resume", "--abort"}, {"doctor", "a"}, {"recover", "a"},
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
	if err != nil || claim.Job == nil || claim.Job.ID != success ||
		len(claim.Expired) != 1 || claim.Expired[0].ID != expiring {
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
