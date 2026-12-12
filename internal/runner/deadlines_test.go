package runner

import (
	"errors"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

func waitForHour(req *model.JobRequest) { req.WaitTimeout = time.Hour }

// A crashed worker's live child becomes a durable block. No further process
// inspection or checkout mutation is allowed just to expire waiting jobs.
func TestWaitingDeadlineBehindOrphanBlock(t *testing.T) {
	var offset atomic.Int64
	var polls atomic.Int64
	h := newHarness(t, func(o *Options) {
		o.Now = func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
		o.NewToken = func() string {
			polls.Add(1)
			return "unused-claim"
		}
		o.IdleTimeout = time.Hour
		o.RecoverLockWait = time.Second
	})
	h.enqueue("job-1", waitForHour)
	h.orphan(model.RecoveryJournal{
		SavedCheckout: &model.SavedCheckout{Commit: baseCommit},
		StageStarted:  true,
		Process:       &model.ProcessIdentity{PID: 7, GroupID: 7, StartID: "1.0"},
	}, model.PhaseRunning, true)
	h.proc.set(func(p *fakeProcess) {
		p.inspect = func(*model.ProcessIdentity) (model.ProcessActivity, error) { return model.ActivityLive, nil }
	})
	h.enqueue("untimed")
	h.enqueue("due", waitForHour)
	h.enqueue("later", func(req *model.JobRequest) { req.WaitTimeout = 3 * time.Hour })
	start := time.Now()
	h.activate()
	before := h.waitFor("orphaned child block", func(s model.QueueSnapshot) bool {
		return s.Block != nil && polls.Load() > 0
	})
	if before.Block.Diagnostic.Code != "process_live" {
		t.Fatalf("expected live process block: %+v", before.Block)
	}
	offset.Store(int64(2 * time.Hour))
	after := h.waitFor("timed out job and pin release", func(s model.QueueSnapshot) bool {
		return findJob(s, "due").Outcome == model.OutcomeTimedOut && !h.repo.pinned("due")
	})
	if n := polls.Load(); n > 1+int64(time.Since(start)/h.r.opts.PollInterval) {
		t.Fatalf("blocked worker spun through %d claims in %s", n, time.Since(start))
	}
	if !reflect.DeepEqual(before.Block, after.Block) || h.proc.inspections() != 1 || h.co.callList() != "" ||
		h.proc.launches() != 0 || !h.repo.pinned("job-1") || findJob(after, "due").ClaimedAt != nil {
		t.Fatalf("expiry changed the block or touched the checkout: %+v", after)
	}
	for _, id := range []string{"later", "untimed"} {
		if j := findJob(after, id); j.Phase != model.PhaseQueued || j.ClaimedAt != nil || !h.repo.pinned(id) {
			t.Fatalf("expiry changed waiting job %+v", j)
		}
	}
	if err := h.r.Recover(t.Context(), h.reg); !errors.Is(err, ports.ErrRecoveryUnsafe) || h.proc.inspections() != 2 {
		t.Fatalf("explicit recovery did not inspect and refuse a live child: %v", err)
	}
	offset.Store(int64(4 * time.Hour))
	h.waitWorkers()
	if h.job("later").Outcome != model.OutcomeTimedOut || h.repo.pinned("later") ||
		h.co.callList() != "" || !h.repo.pinned("job-1") || !h.repo.pinned("untimed") {
		t.Fatal("refused recovery stranded a deadline or modified unrelated state")
	}
}

func TestWaitingDeadlineDuringBlockRecovery(t *testing.T) {
	var offset atomic.Int64
	h := newHarness(t, func(o *Options) {
		o.Now = func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
	})
	h.enqueue("job-1")
	h.co.set(func(c *fakeCheckout) { c.restore = func() error { return errors.New("dirty checkout") } })
	h.activate()
	h.waitWorkers()
	before := h.snapshot()
	if before.Block == nil {
		t.Fatal("expected blocked builder")
	}
	entered, release := make(chan struct{}), make(chan struct{})
	h.co.set(func(c *fakeCheckout) {
		c.restore = func() error {
			close(entered)
			select {
			case <-release:
			case <-t.Context().Done():
			}
			return nil
		}
	})
	done := make(chan error, 1)
	go func() {
		defer close(done)
		done <- h.r.Recover(t.Context(), h.reg)
	}()
	t.Cleanup(func() { <-done }) // Join recovery even if an assertion fails at the barrier.
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("recovery exited before restore: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("recovery never reached restore")
	}
	h.enqueue("due", waitForHour)
	h.activate() // Sees the recovery lock holder.
	offset.Store(int64(2 * time.Hour))
	snap := h.waitFor("timeout during recovery", func(s model.QueueSnapshot) bool {
		return findJob(s, "due").Outcome == model.OutcomeTimedOut && !h.repo.pinned("due")
	})
	if !reflect.DeepEqual(snap.Block, before.Block) || !h.repo.pinned("job-1") || h.proc.launches() != 1 {
		t.Fatalf("expiry interfered with recovery: %+v", snap)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if h.snapshot().Block != nil || h.repo.pinned("job-1") {
		t.Fatal("recovery did not finish")
	}
}

func TestRecoverRestartsPausedDeadline(t *testing.T) {
	h := newHarness(t, func(o *Options) {
		o.Now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	})
	if _, err := h.store.Pause(t.Context(), false, time.Now()); err != nil {
		t.Fatal(err)
	}
	h.enqueue("deadline", waitForHour)
	// The deadline worker died without a lease. Recovery must rearm it
	// without resuming the paused queue.
	if err := h.r.Recover(t.Context(), h.reg); err != nil {
		t.Fatal(err)
	}
	h.waitWorkers()
	if j := h.job("deadline"); j.Outcome != model.OutcomeTimedOut || h.repo.pinned(j.ID) || !h.snapshot().Paused {
		t.Fatalf("recovery left the deadline stranded: %+v", j)
	}
}

func TestRecoverDoesNotMistakeStartupForDeadlineWorker(t *testing.T) {
	h := newHarness(t, func(o *Options) { o.ActivateTimeout = 50 * time.Millisecond })
	if _, err := h.store.Pause(t.Context(), false, time.Now()); err != nil {
		t.Fatal(err)
	}
	h.enqueue("deadline", waitForHour)
	// A format upgrade has both locks but no acknowledgement from a worker.
	for _, name := range []string{startupLockName, workerLockName} {
		lock, ok, err := tryNamedLock(h.dir, name)
		if err != nil || !ok {
			t.Fatal(name, ok, err)
		}
		defer lock.release()
	}
	if err := h.r.Recover(t.Context(), h.reg); !errors.Is(err, ports.ErrWorkerUnavailable) {
		t.Fatalf("recovery reported success before worker readiness: %v", err)
	}
	if !h.snapshot().Paused || !h.repo.pinned("deadline") || h.spawns.Load() != 0 {
		t.Fatal("recovery changed the paused queue during handoff")
	}
}

func TestRecoverRefusesOutstandingMaintenance(t *testing.T) {
	for _, lookupErr := range []error{nil, errors.New("identity unavailable")} {
		h := newHarness(t)
		owner := model.ProcessIdentity{PID: 22, GroupID: 22, StartID: "1.0"}
		h.proc.set(func(p *fakeProcess) {
			p.lookup = func(int) (model.ProcessIdentity, error) { return owner, lookupErr }
		})
		if _, err := h.store.Pause(t.Context(), false, time.Now()); err != nil {
			t.Fatal(err)
		}
		lease := model.MaintenanceLease{Token: "clean", Owner: owner}
		if err := h.store.AcquireMaintenance(t.Context(), lease); err != nil {
			t.Fatal(err)
		}
		if err := h.r.Recover(t.Context(), h.reg); !errors.Is(err, ports.ErrRecoveryUnsafe) {
			t.Fatalf("recovery passed with maintenance still held (lookup %v): %v", lookupErr, err)
		}
		if got := h.snapshot().Maintenance; got == nil || *got != lease || h.co.callList() != "" {
			t.Fatalf("recovery disturbed maintenance: %+v", got)
		}
	}
}

func TestRecoverStaleMaintenanceWithDeadlineWorker(t *testing.T) {
	var offset atomic.Int64
	h := newHarness(t, func(o *Options) {
		o.Now = func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
		o.PollInterval = 100 * time.Millisecond
	})
	if _, err := h.store.Pause(t.Context(), false, time.Now()); err != nil {
		t.Fatal(err)
	}
	owner := model.ProcessIdentity{PID: 22, GroupID: 22, StartID: "1.0"}
	h.proc.set(func(p *fakeProcess) {
		p.lookup = func(int) (model.ProcessIdentity, error) { return owner, nil }
	})
	if err := h.store.AcquireMaintenance(t.Context(), model.MaintenanceLease{Token: "clean", Owner: owner}); err != nil {
		t.Fatal(err)
	}
	h.enqueue("waiting", waitForHour)
	h.activate()
	if err := h.r.Recover(t.Context(), h.reg); !errors.Is(err, ports.ErrRecoveryUnsafe) {
		t.Fatalf("recovered live maintenance: %v", err)
	}

	// The cleaner died between polls. The deadline worker is still alive
	// but doesn't own that lease and should yield to explicit recovery.
	h.proc.set(func(p *fakeProcess) { p.lookup = nil })
	if err := h.r.Recover(t.Context(), h.reg); err != nil {
		t.Fatal(err)
	}
	if s := h.snapshot(); s.Maintenance != nil || !s.Paused || !s.CheckoutVerified || h.co.callList() != "preflight" {
		t.Fatalf("expected verified recovery without dispatch: %+v", s)
	}
	offset.Store(int64(2 * time.Hour))
	h.waitWorkers()
	if h.job("waiting").Outcome != model.OutcomeTimedOut || h.repo.pinned("waiting") {
		t.Fatal("maintenance recovery lost the pending deadline")
	}
}
