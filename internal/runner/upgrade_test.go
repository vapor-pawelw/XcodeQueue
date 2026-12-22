package runner

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

type lockHandoffSpawner struct {
	beforeReady func(context.Context) error
	start       func(context.Context, *workerLock) error
}

func (s lockHandoffSpawner) Spawn(context.Context, model.Registration) (<-chan error, error) {
	panic("state upgrade must hand off its worker lock")
}

func (s lockHandoffSpawner) spawnWithLock(ctx context.Context, _ model.Registration, lock, _ *workerLock, onReady func(context.Context) error) error {
	if onReady != nil {
		if s.beforeReady != nil {
			if err := s.beforeReady(ctx); err != nil {
				return err
			}
		}
		if err := onReady(ctx); err != nil {
			return err
		}
	}
	return s.start(ctx, lock)
}

func TestFreshResumeRearmsDeadlineAfterLateMaintenance(t *testing.T) {
	var offset atomic.Int64
	h := newHarness(t, func(o *Options) {
		o.Now = func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
	})
	if _, err := h.store.Pause(t.Context(), false, time.Now()); err != nil {
		t.Fatal(err)
	}
	job := h.enqueue("waiting", waitForHour)
	owner := model.ProcessIdentity{PID: 22, GroupID: 22, StartID: "1.0"}
	h.proc.set(func(p *fakeProcess) {
		p.lookup = func(int) (model.ProcessIdentity, error) { return owner, nil }
	})
	h.r.deps.Spawner = lockHandoffSpawner{
		// A maintenance client can take the lease after the worker
		// lock changes hands but before startup is acknowledged.
		beforeReady: func(ctx context.Context) error {
			return h.store.AcquireMaintenance(ctx, model.MaintenanceLease{Token: "clean", Owner: owner})
		},
		start: h.serveInherited,
	}
	if err := h.r.ResumeFresh(t.Context(), h.reg, h.snapshot().DispatchToken()); !errors.Is(err, ports.ErrInvalidTransition) {
		t.Fatalf("resume during maintenance: %v", err)
	}
	offset.Store(int64(2 * time.Hour))
	h.waitWorkers()
	snap := h.snapshot()
	if !snap.Paused || snap.Maintenance == nil || snap.Maintenance.Token != "clean" ||
		h.job(job.ID).Outcome != model.OutcomeTimedOut || h.repo.pinned(job.ID) || h.co.callList() != "" {
		t.Fatalf("refused resume stranded a deadline or changed maintenance: %+v", snap)
	}
}

func TestStateUpgradeHoldsActualWorkerLockThroughSpawn(t *testing.T) {
	h := newHarness(t)
	assertLocked := func() {
		t.Helper()
		lock, acquired, err := tryLock(h.dir)
		lock.release()
		if err != nil || acquired {
			t.Fatalf("another worker could acquire the lock: acquired=%t, err=%v", acquired, err)
		}
	}
	var inherited *os.File
	defer func() {
		if inherited != nil {
			inherited.Close()
		}
	}()
	written := false
	h.r.deps.Spawner = lockHandoffSpawner{start: func(_ context.Context, lock *workerLock) error {
		if !written {
			t.Fatal("handoff started before the state write")
		}
		assertLocked()
		fd, err := syscall.Dup(int(lock.f.Fd()))
		if err != nil {
			return err
		}
		inherited = os.NewFile(uintptr(fd), "worker child")
		return nil
	}}
	activationErr, writeErr := h.r.UpgradeState(t.Context(), h.reg, func(context.Context) error {
		assertLocked()
		written = true
		return nil
	})
	if activationErr != nil || writeErr != nil || inherited == nil {
		t.Fatalf("state upgrade: %v, %v, inherited=%v", activationErr, writeErr, inherited)
	}
	assertLocked()
	inherited.Close()
	inherited = nil
	if held, err := lockHeld(h.dir); err != nil || held {
		t.Fatalf("closing the inherited reference did not release ownership: held=%t, err=%v", held, err)
	}
}

// The fake builder keeps the standard journal assertions for the test job.
type snapshotHandoffCheckout struct{ ports.Checkout }

func (c snapshotHandoffCheckout) PreflightSnapshot(ctx context.Context, b model.Builder, src model.Source) (model.SavedCheckout, error) {
	return c.Preflight(ctx, b, src.Commit)
}

func (c snapshotHandoffCheckout) StageSnapshot(ctx context.Context, b model.Builder, src model.Source, saved model.SavedCheckout) error {
	return c.Stage(ctx, b, src.Commit, saved)
}

func (c snapshotHandoffCheckout) RestoreSnapshot(ctx context.Context, b model.Builder, commit string, saved model.SavedCheckout) error {
	return c.Restore(ctx, b, commit, saved)
}

func (snapshotHandoffCheckout) VerifySnapshot(context.Context, model.Builder, string, map[string]model.LFSPayload) error {
	return nil
}

func prepareSnapshotHandoff(t *testing.T, h *harness) func(context.Context) error {
	t.Helper()
	h.r.deps.Checkout = snapshotHandoffCheckout{h.co}
	source := t.TempDir()
	return func(context.Context) error {
		h.enqueue("snapshot", func(req *model.JobRequest) {
			req.SourceMode = model.SourceSnapshot
			req.Source.Worktree = source
		})
		return nil
	}
}

func (h *harness) serveInherited(_ context.Context, lock *workerLock) error {
	fd, err := syscall.Dup(int(lock.f.Fd()))
	if err != nil {
		return err
	}
	inherited := &workerLock{f: os.NewFile(uintptr(fd), "worker child")}
	h.spawns.Add(1)
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		if err := h.r.serve(h.ctx, h.dir, inherited, nil); err != nil && h.ctx.Err() == nil {
			h.errs <- err
		}
	}()
	return nil
}

func TestRefusedUpgradeRearmsPausedDeadline(t *testing.T) {
	var offset atomic.Int64
	h := newHarness(t, func(o *Options) {
		o.Now = func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
		o.ActivateTimeout = time.Second
	})
	h.r.deps.Spawner = lockHandoffSpawner{start: h.serveInherited}
	if _, err := h.store.Pause(t.Context(), false, time.Now()); err != nil {
		t.Fatal(err)
	}
	job := h.enqueue("waiting", waitForHour)
	owner := model.ProcessIdentity{PID: 22, GroupID: 22, StartID: "1.0"}
	h.proc.set(func(p *fakeProcess) {
		p.lookup = func(int) (model.ProcessIdentity, error) { return owner, nil }
	})
	h.activate()
	source := t.TempDir()
	activationErr, writeErr := h.r.UpgradeState(t.Context(), h.reg, func(ctx context.Context) error {
		// Cleanup can acquire its lease independently of the worker lock,
		// between the upgrade's initial check and the v3 admission.
		if err := h.store.AcquireMaintenance(ctx, model.MaintenanceLease{Token: "clean", Owner: owner}); err != nil {
			return err
		}
		req := job.Request
		req.SourceMode, req.Source.Worktree = model.SourceSnapshot, source
		_, err := h.store.Enqueue(ctx, "rejected", req, time.Now())
		return err
	})
	if activationErr != nil || !errors.Is(writeErr, ports.ErrStateUpgradeBusy) {
		t.Fatalf("concurrent maintenance upgrade: %v, %v", activationErr, writeErr)
	}
	offset.Store(int64(2 * time.Hour))
	h.waitWorkers()
	snap := h.snapshot()
	if snap.HasSnapshots() || !snap.Paused || snap.Maintenance == nil || snap.Maintenance.Token != "clean" ||
		h.job(job.ID).Outcome != model.OutcomeTimedOut || h.repo.pinned(job.ID) || h.co.callList() != "" {
		t.Fatalf("refused upgrade stranded a deadline or changed maintenance: %+v", snap)
	}
}

func TestRefusedUpgradeDoesNotRecoverAnOrphan(t *testing.T) {
	h := newHarness(t, func(o *Options) { o.LockRetry = time.Second })
	h.enqueue("job-1")
	h.orphan(model.RecoveryJournal{
		StageStarted: true, SavedCheckout: &model.SavedCheckout{Commit: baseCommit},
	}, model.PhaseRestoring, false)
	h.r.deps.Spawner = lockHandoffSpawner{start: func(context.Context, *workerLock) error {
		h.spawns.Add(1)
		return errors.New("refusal started a worker for an existing orphan")
	}}
	refuse := func() error {
		activationErr, writeErr := h.r.UpgradeState(h.ctx, h.reg, func(context.Context) error {
			return errors.New("upgraded with an orphaned lease")
		})
		if activationErr != nil {
			return activationErr
		}
		return writeErr
	}
	if err := refuse(); !errors.Is(err, ports.ErrStateUpgradeBusy) || h.spawns.Load() != 0 {
		t.Fatalf("refusal without an owner: %v, starts=%d", err, h.spawns.Load())
	}
	if _, err := h.store.Pause(t.Context(), false, time.Now()); err != nil {
		t.Fatal(err)
	}
	h.enqueue("waiting", waitForHour)
	if err := refuse(); !errors.Is(err, ports.ErrStateUpgradeBusy) || h.spawns.Load() != 0 {
		t.Fatalf("refusal with a paused deadline: %v, starts=%d", err, h.spawns.Load())
	}

	// A lock holder can also die after the requester asks it to yield.
	owner, held, err := tryLock(h.dir)
	if err != nil || !held {
		t.Fatalf("reserve worker: held=%t, err=%v", held, err)
	}
	defer owner.release()
	done := make(chan error, 1)
	go func() { done <- refuse() }()
	h.waitFor("upgrade request", func(model.QueueSnapshot) bool {
		requested, err := recoveryRequested(h.dir)
		return err == nil && requested
	})
	owner.release()
	if err := <-done; !errors.Is(err, ports.ErrStateUpgradeBusy) || h.spawns.Load() != 0 ||
		h.snapshot().Active == nil || !h.repo.pinned("job-1") || !h.repo.pinned("waiting") ||
		h.job("waiting").Phase != model.PhaseQueued || h.co.callList() != "" {
		t.Fatalf("refusal after a crash: %v, starts=%d", err, h.spawns.Load())
	}
}

func TestActivationObservesStartupBeforeHandoffIsReady(t *testing.T) {
	var offset atomic.Int64
	h := newHarness(t, func(o *Options) {
		o.IdleTimeout = time.Second
		o.Now = func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
	})
	h.enqueue("waiting", waitForHour)
	write := prepareSnapshotHandoff(t, h)
	started, allowReady := make(chan struct{}), make(chan struct{})
	h.r.deps.Spawner = lockHandoffSpawner{start: func(ctx context.Context, lock *workerLock) error {
		close(started)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-allowReady:
		}
		return h.serveInherited(ctx, lock)
	}}
	finished := make(chan error, 1)
	go func() {
		activationErr, writeErr := h.r.UpgradeState(h.ctx, h.reg, write)
		finished <- errors.Join(activationErr, writeErr)
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("snapshot handoff did not start")
	}
	if job := h.job("snapshot"); job.Phase != model.PhaseQueued {
		t.Fatalf("admission did not remain queued before readiness: %+v", job)
	}
	offset.Store(int64(2 * time.Hour))
	h.waitFor("existing deadline during handoff", func(s model.QueueSnapshot) bool {
		return findJob(s, "waiting").Outcome == model.OutcomeTimedOut && !h.repo.pinned("waiting")
	})

	// A lock probe alone would return success here, even though no child
	// is ready and the upgrade still owns the worker lock.
	short, cancel := context.WithTimeout(h.ctx, 25*time.Millisecond)
	defer cancel()
	err := h.r.Activate(short, h.reg)
	if !errors.Is(err, ports.ErrWorkerUnavailable) || !strings.Contains(err.Error(), "worker startup") {
		t.Fatalf("concurrent activation before readiness: %v", err)
	}
	waiting := make(chan error, 1)
	go func() { waiting <- h.r.Activate(h.ctx, h.reg) }()
	close(allowReady)
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if err := <-waiting; err != nil {
		t.Fatalf("concurrent activation after readiness: %v", err)
	}
	if job := h.waitTerminal("snapshot"); job.Outcome != model.OutcomeSucceeded || h.proc.launches() != 1 {
		t.Fatalf("handoff job %+v, launches %d", job, h.proc.launches())
	}
}

func TestFailedHandoffYieldsOwnershipForResume(t *testing.T) {
	for _, mode := range []string{"exit", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t, func(o *Options) { o.ActivateTimeout = 400 * time.Millisecond })
			write := prepareSnapshotHandoff(t, h)
			if _, err := h.store.Pause(h.ctx, false, time.Now()); err != nil {
				t.Fatal(err)
			}
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			h.r.deps.Spawner = ExecSpawner{
				Command: func(model.Registration) (string, []string, error) {
					return exe, []string{"-test.run=^TestStartupFixtureProcess$", "--"}, nil
				},
				Env: append(os.Environ(), "XQ_TEST_STARTUP_FIXTURE="+mode),
			}
			activationErr, writeErr := h.r.UpgradeState(h.ctx, h.reg, write)
			if writeErr != nil || activationErr == nil || !strings.Contains(activationErr.Error(), "did not acknowledge startup") {
				t.Fatalf("state upgrade: %v, %v", activationErr, writeErr)
			}
			for _, name := range []string{workerLockName, startupLockName} {
				lock, acquired, err := tryNamedLock(h.dir, name)
				lock.release()
				if err != nil || !acquired {
					t.Fatalf("failed child still owns %s: acquired=%t, err=%v", name, acquired, err)
				}
			}
			if job := h.job("snapshot"); job.Phase != model.PhaseQueued || !h.repo.pinned(job.ID) {
				t.Fatalf("failed startup lost the queued job or pin: %+v", job)
			}
			h.r.deps.Spawner = h
			if err := h.store.Resume(h.ctx); err != nil {
				t.Fatal(err)
			}
			h.activate()
			h.activate()
			if job := h.waitTerminal("snapshot"); job.Outcome != model.OutcomeSucceeded || h.proc.launches() != 1 {
				t.Fatalf("resume job %+v, launches %d", job, h.proc.launches())
			}
			h.waitWorkers()
			if h.repo.pinned("snapshot") {
				t.Fatal("terminal job kept the pin")
			}
		})
	}
}

func TestAcknowledgedHandoffWorkerOutlivesActivationContext(t *testing.T) {
	h := newHarness(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	h.r.deps.Spawner = ExecSpawner{
		Command: func(model.Registration) (string, []string, error) {
			return exe, []string{"-test.run=^TestStartupFixtureProcess$", "--"}, nil
		},
		Env: append(os.Environ(), "XQ_TEST_STARTUP_FIXTURE=ready"),
	}
	done := filepath.Join(h.dir, "finish-startup-fixture")
	t.Cleanup(func() {
		if err := os.WriteFile(done, nil, 0o600); err != nil {
			t.Error(err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if held, err := lockHeld(h.dir); err == nil && !held {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Error("startup fixture did not release its worker lock")
	})
	ctx, cancel := context.WithCancel(h.ctx)
	if err := h.r.Activate(ctx, h.reg); err != nil {
		cancel()
		t.Fatal(err)
	}
	cancel()
	deadline := time.Now().Add(time.Second)
	for {
		_, err := os.Stat(filepath.Join(h.dir, "startup-fixture-dispatching"))
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker never received dispatch permission: %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if held, err := lockHeld(h.dir); err != nil || !held {
		t.Fatalf("cancelled activation terminated the authorized worker: held=%t, err=%v", held, err)
	}
}

func TestStartupFixtureProcess(_ *testing.T) {
	switch os.Getenv("XQ_TEST_STARTUP_FIXTURE") {
	case "exit":
		os.Exit(42)
	case "timeout":
		// Inherited descriptors stay open until the starter cancels
		// this child. It never grants itself permission to dispatch.
		time.Sleep(time.Minute)
		os.Exit(43)
	case "ready":
		ready := os.NewFile(inheritedReadyFD, "fixture readiness")
		permit := os.NewFile(inheritedPermitFD, "fixture permission")
		startup := os.NewFile(inheritedStartupFD, "fixture startup lock")
		if _, err := ready.Write([]byte{workerReady}); err != nil {
			os.Exit(44)
		}
		ready.Close()
		var grant [1]byte
		if _, err := io.ReadFull(permit, grant[:]); err != nil || grant[0] != workerPermit {
			os.Exit(45)
		}
		permit.Close()
		startup.Close()
		if err := os.WriteFile("startup-fixture-dispatching", nil, 0o600); err != nil {
			os.Exit(46)
		}
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			if _, err := os.Stat("finish-startup-fixture"); err == nil {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		os.Exit(47)
	}
}
