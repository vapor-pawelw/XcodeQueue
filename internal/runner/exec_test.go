package runner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
	"xcodequeue/internal/process"
	"xcodequeue/internal/store"
)

const helperEnv = "XQ_RUNNER_TEST_HELPER"

// helperRepo reports the registration recorded in queue state.
type helperRepo struct {
	fakeRepo
	reg model.Registration
}

func (r *helperRepo) Registration(context.Context, model.Repository) (model.Registration, error) {
	return r.reg, nil
}

func (r *helperRepo) Unpin(context.Context, model.Repository, string, string) error { return nil }

type noCheckout struct{}

func (noCheckout) Preflight(context.Context, model.Builder, string) (model.SavedCheckout, error) {
	return model.SavedCheckout{Commit: baseCommit}, nil
}
func (noCheckout) Stage(context.Context, model.Builder, string, model.SavedCheckout) error {
	return nil
}
func (noCheckout) Restore(context.Context, model.Builder, string, model.SavedCheckout) error {
	return nil
}

type noAssets struct{}

func (noAssets) Materialize(context.Context, ports.AssetRequest) ([]model.AssetDiagnostic, error) {
	return nil, nil
}

func helperRunner(t *testing.T, stateDir string) *Runner {
	st, err := store.New(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := st.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	r, err := New(Deps{
		Repository: &helperRepo{reg: snap.Registration},
		OpenStore:  func(string) (ports.Store, error) { return st, nil },
		Checkout:   noCheckout{},
		Assets:     noAssets{},
		Process:    process.New(process.Options{GracePeriod: time.Second, TermPeriod: time.Second, KillPeriod: time.Second}),
		Spawner: ExecSpawner{
			Command: func(model.Registration) (string, []string, error) {
				return os.Args[0], []string{"-test.run=^TestHelperProcess$", "--"}, nil
			},
			Env: append(os.Environ(), helperEnv+"=worker"),
		},
	}, Options{PollInterval: 10 * time.Millisecond, CancelPollInterval: 10 * time.Millisecond, IdleTimeout: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// TestHelperProcess is the worker and submitter executable for
// TestDetachedWorkerSurvivesSubmitter.
func TestHelperProcess(t *testing.T) {
	mode := os.Getenv(helperEnv)
	if mode == "" {
		t.Skip("helper process")
	}
	dir := os.Getenv("XQ_RUNNER_TEST_STATE")
	r := helperRunner(t, dir)
	switch mode {
	case "worker":
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
		defer stop()
		serve := r.Serve
		if os.Args[len(os.Args)-1] == InheritWorkerLockFlag {
			serve = r.ServeInherited
		}
		if err := serve(ctx, dir); err != nil {
			t.Fatal(err)
		}
	case "submitter":
		snap, _ := store.New(dir)
		s, _ := snap.Snapshot(context.Background())
		if err := r.Activate(context.Background(), s.Registration); err != nil {
			t.Fatal(err)
		}
	}
	os.Exit(0) // Skip test framework output and leave a detached worker behind.
}

func TestDetachedWorkerSurvivesSubmitter(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("process supervision is implemented for macOS")
	}
	dir, builder := t.TempDir(), t.TempDir()
	reg := model.Registration{
		Repository: model.Repository{ID: "repo", GitCommonDir: builder + "/.git", MainWorktree: builder, StateDir: dir},
		Builder:    model.Builder{Mode: model.BuilderDedicated, Path: builder},
	}
	st, _ := store.New(dir)
	if err := st.Initialize(t.Context(), reg); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Enqueue(t.Context(), "job-1", model.JobRequest{
		Source: model.Source{Worktree: builder, WorkingDir: ".", Commit: jobCommit},
		Argv:   []string{"/bin/sh", "-c", "sleep 0.5; echo detached-output"},
	}, time.Now()); err != nil {
		t.Fatal(err)
	}

	submitter := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$")
	// The race runtime otherwise sleeps for a second before exiting.
	submitter.Env = append(os.Environ(), helperEnv+"=submitter", "XQ_RUNNER_TEST_STATE="+dir, "GORACE=atexit_sleep_ms=0")
	outFile, err := os.CreateTemp(t.TempDir(), "submitter")
	if err != nil {
		t.Fatal(err)
	}
	submitter.Stdout, submitter.Stderr = outFile, outFile
	err = submitter.Run()
	outFile.Close()
	out, _ := os.ReadFile(outFile.Name())
	if err != nil {
		t.Fatalf("submitter: %v\n%s", err, out)
	}
	submitterExited := time.Now()
	if held, _ := lockHeld(dir); !held {
		logs, _ := os.ReadFile(WorkerLogPath(dir))
		snap, _ := st.Snapshot(t.Context())
		t.Fatalf("no detached worker holds the lock after the submitter exited; submitter:\n%s\nworker log:\n%s\nstate %+v", out, logs, snap)
	}

	deadline := time.Now().Add(20 * time.Second)
	var job model.Job
	for {
		snap, err := st.Snapshot(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if j := findJob(snap, "job-1"); j.Outcome != "" {
			job = *j
			break
		}
		if time.Now().After(deadline) {
			logs, _ := os.ReadFile(WorkerLogPath(dir))
			t.Fatalf("job did not finish; worker log:\n%s", logs)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if job.Outcome != model.OutcomeSucceeded || job.ExitedAt == nil || !job.ExitedAt.After(submitterExited) {
		t.Fatalf("job %+v did not complete after the submitter exited at %s", job, submitterExited)
	}
	tail, err := process.Logs{}.Tail(t.Context(), ports.LogLocation{StateDir: dir, JobID: "job-1"}, 5)
	if err != nil || !strings.Contains(string(tail), "detached-output") {
		t.Fatalf("log tail %q %v", tail, err)
	}
	for held, _ := lockHeld(dir); held; held, _ = lockHeld(dir) {
		if time.Now().After(deadline) {
			t.Fatal("detached worker did not exit when idle")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestWorkerDeathKeepsBuilderBlocked(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("process supervision is implemented for macOS")
	}
	dir, builder := t.TempDir(), t.TempDir()
	reg := model.Registration{
		Repository: model.Repository{ID: "repo", GitCommonDir: builder + "/.git", MainWorktree: builder, StateDir: dir},
		Builder:    model.Builder{Mode: model.BuilderDedicated, Path: builder},
	}
	st, _ := store.New(dir)
	if err := st.Initialize(t.Context(), reg); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(builder, "finished")
	if _, err := st.Enqueue(t.Context(), "job-1", model.JobRequest{
		Source: model.Source{Worktree: builder, WorkingDir: ".", Commit: jobCommit},
		Argv:   []string{"/bin/sh", "-c", "echo started; sleep 2; touch finished"},
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	submitter := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$")
	submitter.Env = append(os.Environ(), helperEnv+"=submitter", "XQ_RUNNER_TEST_STATE="+dir, "GORACE=atexit_sleep_ms=0")
	if out, err := submitter.CombinedOutput(); err != nil {
		t.Fatalf("submitter: %v\n%s", err, out)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		snap, err := st.Snapshot(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		tail, _ := process.Logs{}.Tail(t.Context(), ports.LogLocation{StateDir: dir, JobID: "job-1"}, 5)
		if snap.Active != nil && snap.Active.Journal.Process != nil && strings.Contains(string(tail), "started") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("job did not start with a journaled process identity")
		}
		time.Sleep(10 * time.Millisecond)
	}
	pidText, err := os.ReadFile(WorkerPIDPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidText)))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid worker PID %q", pidText)
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	for held, _ := lockHeld(dir); held; held, _ = lockHeld(dir) {
		if time.Now().After(deadline) {
			t.Fatal("killed worker did not release its lock")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// The orphaned child is still running in its own session: recovery
	// inspects it, never signals it, and keeps the builder blocked.
	r := helperRunner(t, dir)
	if err := r.Recover(t.Context(), reg); !errors.Is(err, ports.ErrRecoveryUnsafe) {
		t.Fatalf("recover with a live child: %v", err)
	}
	snap, _ := st.Snapshot(t.Context())
	if snap.Block == nil || snap.Block.Diagnostic.Code != "process_live" {
		t.Fatalf("block %+v", snap.Block)
	}
	if job := findJob(snap, "job-1"); job.Outcome != model.OutcomeFailed || job.Diagnostic.Code != "worker_interrupted" {
		t.Fatalf("job %+v", job)
	}
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("orphaned child was stopped or never finished")
		}
		time.Sleep(20 * time.Millisecond)
	}
	for {
		err := r.Recover(t.Context(), reg)
		if err == nil {
			break
		}
		if !errors.Is(err, ports.ErrRecoveryUnsafe) || time.Now().After(deadline) {
			t.Fatalf("recover after the child exited: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if snap, _ := st.Snapshot(t.Context()); snap.Block != nil || !snap.CheckoutVerified {
		t.Fatalf("not recovered: %+v", snap)
	}
}

func TestWorkerDeathBeforeProcessIdentityKeepsBuilderBlocked(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("process supervision is implemented for macOS")
	}
	h := newHarness(t)
	job := h.enqueue("job-1", func(req *model.JobRequest) {
		// macOS can redact the environment of this Apple-signed binary.
		req.Argv = []string{"/bin/sleep", "600"}
	})
	// Recreate the durable state after launch intent was written and the
	// command was spawned, with no worker left to record its identity.
	h.orphan(model.RecoveryJournal{
		SavedCheckout: &model.SavedCheckout{Commit: baseCommit},
		StageStarted:  true,
		LaunchPending: true,
	}, model.PhaseRunning, false)
	supervisor := process.New(process.Options{
		GracePeriod: time.Second, TermPeriod: time.Second, KillPeriod: time.Second,
	})
	h.r.deps.Process = supervisor
	ctx := t.Context()
	launch, err := supervisor.Start(ctx, jobSpec(h.reg, job))
	handle := launch.Handle
	stop := func() {
		t.Helper()
		handle.RequestStop()
		select {
		case <-handle.Done():
		case <-time.After(10 * time.Second):
			t.Fatal("test process did not stop")
		}
	}
	if handle != nil {
		t.Cleanup(stop)
	}
	if err != nil || handle == nil {
		t.Fatalf("launch sleep: %v", err)
	}
	id := handle.Identity()
	err = h.r.Recover(ctx, h.reg)
	if live, lookupErr := supervisor.LookupIdentity(ctx, id.PID); lookupErr != nil || live != id {
		t.Fatalf("test process did not survive recovery: got %+v, %v, want %+v", live, lookupErr, id)
	}
	snap := h.snapshot()
	if !errors.Is(err, ports.ErrRecoveryUnsafe) || snap.Block == nil || snap.CheckoutVerified || h.co.callList() != "" {
		t.Fatalf("recovery while sleep PID %d is live: err=%v block=%+v checkout verified=%v checkout calls=%q",
			id.PID, err, snap.Block, snap.CheckoutVerified, h.co.callList())
	}
	if code := snap.Block.Diagnostic.Code; code != "process_unverified" && code != "process_live" {
		t.Fatalf("unexpected block diagnostic: %+v", snap.Block.Diagnostic)
	}
	if !h.repo.pinned(job.ID) {
		t.Fatal("source ref was released while the process was live")
	}

	stop()
	if _, err := supervisor.LookupIdentity(ctx, id.PID); !errors.Is(err, ports.ErrProcessMissing) {
		t.Fatalf("test process was not verified stopped: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if err := h.r.Recover(ctx, h.reg); err == nil {
			break
		} else if !errors.Is(err, ports.ErrRecoveryUnsafe) || time.Now().After(deadline) {
			t.Fatalf("recover after sleep stopped: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if snap := h.snapshot(); snap.Block != nil || !snap.CheckoutVerified || h.co.callList() != "restore" || h.repo.pinned(job.ID) {
		t.Fatalf("recovery after sleep stopped: block=%+v checkout verified=%v checkout calls=%q source pinned=%v",
			snap.Block, snap.CheckoutVerified, h.co.callList(), h.repo.pinned(job.ID))
	}
}
