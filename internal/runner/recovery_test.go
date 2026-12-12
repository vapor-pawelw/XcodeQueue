package runner

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

var errorsIs = errors.Is

// orphan leaves job-1 claimed with the journal a crashed worker recorded.
func (h *harness) orphan(journal model.RecoveryJournal, phase model.JobPhase, started bool) {
	h.t.Helper()
	ctx := h.t.Context()
	res, err := h.store.Claim(ctx, "crashed-lease", time.Now())
	if err != nil || res.Job == nil || res.Job.ID != "job-1" {
		h.t.Fatalf("claim: %+v %v", res, err)
	}
	u := ports.ActiveUpdate{Journal: &journal}
	if phase != "" {
		u.Phase = phase
	}
	if started {
		now := time.Now()
		u.StartedAt = &now
	}
	if err := h.store.UpdateActive(ctx, "crashed-lease", u); err != nil {
		h.t.Fatal(err)
	}
}

func TestCrashRecovery(t *testing.T) {
	saved := &model.SavedCheckout{Commit: baseCommit, BranchRef: "refs/heads/main"}
	identity := &model.ProcessIdentity{PID: 4242, GroupID: 4242, StartID: "1.000001"}
	cases := []struct {
		name      string
		journal   model.RecoveryJournal
		phase     model.JobPhase
		started   bool
		inspect   model.ProcessActivity
		restore   error
		wantBlock string // Block code, or "" when the builder is recovered.
		requeued  bool
		inspects  int
		restores  int
	}{
		{name: "claimed before staging", requeued: true},
		{name: "staging intent", journal: model.RecoveryJournal{SavedCheckout: saved, StageStarted: true},
			restores: 1},
		{name: "staging intent, unsafe checkout", journal: model.RecoveryJournal{SavedCheckout: saved, StageStarted: true},
			restore: errors.New("tracked change"), wantBlock: "restore_failed", restores: 1},
		{name: "launch without identity, verified absent",
			journal: model.RecoveryJournal{SavedCheckout: saved, StageStarted: true, LaunchPending: true},
			phase:   model.PhaseRunning, inspect: model.ActivityStopped, inspects: 1, restores: 1},
		{name: "launch without identity, marked process found",
			journal: model.RecoveryJournal{SavedCheckout: saved, StageStarted: true, LaunchPending: true},
			phase:   model.PhaseRunning, inspect: model.ActivityLive, wantBlock: "process_live", inspects: 1},
		{name: "recorded group still live",
			journal: model.RecoveryJournal{SavedCheckout: saved, StageStarted: true, Process: identity},
			phase:   model.PhaseRunning, started: true, inspect: model.ActivityLive, wantBlock: "process_live", inspects: 1},
		{name: "recorded group unverified",
			journal: model.RecoveryJournal{SavedCheckout: saved, StageStarted: true, Process: identity},
			phase:   model.PhaseStopping, started: true, inspect: model.ActivityUnverified, wantBlock: "process_unverified", inspects: 1},
		{name: "recorded group stopped",
			journal: model.RecoveryJournal{SavedCheckout: saved, StageStarted: true, Process: identity},
			phase:   model.PhaseRunning, started: true, inspect: model.ActivityStopped, inspects: 1, restores: 1},
		{name: "process stopped before crash",
			journal: model.RecoveryJournal{SavedCheckout: saved, StageStarted: true, Process: identity, ProcessStopped: true},
			phase:   model.PhaseRestoring, started: true, restores: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.enqueue("job-1")
			h.enqueue("job-2")
			h.orphan(tc.journal, tc.phase, tc.started)
			h.proc.set(func(p *fakeProcess) {
				p.inspect = func(*model.ProcessIdentity) (model.ProcessActivity, error) {
					if tc.inspect == model.ActivityUnverified {
						return tc.inspect, errors.New("state unreadable")
					}
					return tc.inspect, nil
				}
			})
			h.co.set(func(c *fakeCheckout) { c.restore = func() error { return tc.restore } })

			h.activate()
			if tc.wantBlock == "" {
				h.waitTerminal("job-2")
			}
			h.waitWorkers()
			snap := h.snapshot()
			job1 := *findJob(snap, "job-1")
			wantRestores := tc.restores
			if tc.wantBlock == "" {
				wantRestores++ // job-2
				if tc.requeued {
					wantRestores++
				}
			}
			if h.proc.inspections() != tc.inspects || h.co.count("restore") != wantRestores {
				t.Fatalf("inspections %d restores %d", h.proc.inspections(), h.co.count("restore"))
			}
			if tc.wantBlock != "" {
				if snap.Block == nil || snap.Block.Diagnostic.Code != tc.wantBlock {
					t.Fatalf("block %+v", snap.Block)
				}
				if snap.Block.Active == nil || snap.Block.Active.Journal.StageStarted != tc.journal.StageStarted {
					t.Fatal("block lost the lease evidence")
				}
				if job1.Outcome != model.OutcomeFailed || job1.Diagnostic.Code != "worker_interrupted" {
					t.Fatalf("job-1: %+v", job1)
				}
				if !h.repo.pinned("job-1") || findJob(snap, "job-2").ClaimedAt != nil || h.proc.launches() != 0 {
					t.Fatal("dispatched or unpinned while the builder state is unknown")
				}
				return
			}
			if snap.Block != nil || !snap.CheckoutVerified {
				t.Fatalf("builder not recovered: %+v", snap)
			}
			if tc.requeued {
				if job1.Outcome != model.OutcomeSucceeded || h.proc.spec(0).Log.JobID != "job-1" {
					t.Fatalf("requeued job must run first: %+v", job1)
				}
			} else if job1.Outcome != model.OutcomeFailed || job1.Diagnostic.Code != "worker_interrupted" || h.repo.pinned("job-1") {
				t.Fatalf("job-1: %+v", job1)
			}
		})
	}
}

func TestRecoverOrphanFromCLI(t *testing.T) {
	h := newHarness(t)
	h.enqueue("job-1")
	h.orphan(model.RecoveryJournal{
		SavedCheckout: &model.SavedCheckout{Commit: baseCommit},
		StageStarted:  true,
		Process:       &model.ProcessIdentity{PID: 7, GroupID: 7, StartID: "1.0"},
	}, model.PhaseRunning, true)
	h.proc.set(func(p *fakeProcess) {
		p.inspect = func(*model.ProcessIdentity) (model.ProcessActivity, error) { return model.ActivityLive, nil }
	})
	// A worker holding the lock owns an active lease, so Recover leaves it.
	lock, ok, err := tryLock(h.dir)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if err := h.r.Recover(t.Context(), h.reg); err != nil {
		t.Fatal(err)
	}
	if h.snapshot().Active == nil || h.proc.inspections() != 0 {
		t.Fatal("Recover touched a lease owned by a live worker")
	}
	lock.release()

	err = h.r.Recover(t.Context(), h.reg)
	if !errors.Is(err, ports.ErrRecoveryUnsafe) {
		t.Fatalf("recover: %v", err)
	}
	if b := h.snapshot().Block; b == nil || b.Diagnostic.Code != "process_live" || h.co.count("restore") != 0 {
		t.Fatalf("block %+v", b)
	}
	h.proc.set(func(p *fakeProcess) { p.inspect = nil })
	if err := h.r.Recover(t.Context(), h.reg); err != nil {
		t.Fatal(err)
	}
	if h.snapshot().Block != nil || h.repo.pinned("job-1") || h.co.count("restore") != 1 {
		t.Fatal("verified recovery did not clear the block")
	}
}

func TestRecoverWaitsForWorkerLock(t *testing.T) {
	h := newHarness(t, func(o *Options) { o.RecoverLockWait = 30 * time.Millisecond })
	h.enqueue("job-1")
	h.co.set(func(c *fakeCheckout) { c.restore = func() error { return errors.New("dirty") } })
	h.activate()
	h.waitTerminal("job-1")
	h.waitWorkers()
	h.co.set(func(c *fakeCheckout) { c.restore = nil })
	lock, _, _ := tryLock(h.dir)
	if err := h.r.Recover(t.Context(), h.reg); !errors.Is(err, ports.ErrRecoveryUnsafe) {
		t.Fatalf("recover while another owner holds the lock: %v", err)
	}
	lock.release()
	if err := h.r.Recover(t.Context(), h.reg); err != nil {
		t.Fatal(err)
	}
}

func TestNoDispatchFromUnknownState(t *testing.T) {
	t.Run("corrupt state", func(t *testing.T) {
		h := newHarness(t)
		h.enqueue("job-1")
		if err := os.WriteFile(h.store.StatePath(), []byte("{garbage"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := h.r.Serve(t.Context(), h.dir); !errors.Is(err, ports.ErrInvalidState) {
			t.Fatalf("serve: %v", err)
		}
		if h.co.callList() != "" || h.proc.launches() != 0 {
			t.Fatal("dispatched from corrupt state")
		}
	})
	t.Run("registration mismatch", func(t *testing.T) {
		h := newHarness(t)
		h.enqueue("job-1")
		other := h.reg
		other.Builder.Path = t.TempDir()
		h.repo.h = &harness{reg: other}
		if err := h.r.Serve(t.Context(), h.dir); !errors.Is(err, ports.ErrRegistrationConflict) {
			t.Fatalf("serve: %v", err)
		}
		if err := h.r.Recover(t.Context(), other); !errors.Is(err, ports.ErrRegistrationConflict) {
			t.Fatalf("recover: %v", err)
		}
		if h.co.callList() != "" || h.job("job-1").ClaimedAt != nil {
			t.Fatal("dispatched with a mismatched registration")
		}
	})
	t.Run("unverifiable restore after crash", func(t *testing.T) {
		h := newHarness(t)
		h.enqueue("job-1")
		h.orphan(model.RecoveryJournal{SavedCheckout: &model.SavedCheckout{Commit: baseCommit}, StageStarted: true}, "", false)
		h.co.set(func(c *fakeCheckout) { c.restore = func() error { return errors.New("unknown files") } })
		h.enqueue("job-2")
		h.activate()
		h.waitWorkers()
		if h.snapshot().Block == nil || h.job("job-2").ClaimedAt != nil {
			t.Fatal("dispatched after an unverifiable restore")
		}
	})
}

func TestPauseBetweenJobs(t *testing.T) {
	h := newHarness(t)
	var once sync.Once
	h.r.hooks.afterFinalize = func(job model.Job) {
		once.Do(func() {
			if _, err := h.store.Pause(t.Context(), false, time.Now()); err != nil {
				t.Error(err)
			}
		})
	}
	h.enqueue("job-1")
	h.enqueue("job-2")
	h.activate()
	h.waitTerminal("job-1")
	h.waitWorkers()
	if j := h.job("job-2"); j.ClaimedAt != nil || h.proc.launches() != 1 {
		t.Fatalf("job dispatched after a pause at handoff: %+v", j)
	}
}

// The abort races the child's exit and the job's finalization. The next claim
// is ordered after the abort commits, so the race resolves either way within
// the completion handoff: job-1 succeeds or is cancelled, and job-2 never
// starts.
func TestAbortConcurrentWithCompletion(t *testing.T) {
	for i := range 40 {
		h := newHarness(t)
		h.quiet.Store(true)
		h.proc.set(func(p *fakeProcess) { p.behave = waitForever })
		h.enqueue("job-1")
		h.enqueue("job-2")
		h.activate()
		handle := h.proc.handle(0)
		h.waitFor("running", func(s model.QueueSnapshot) bool { return findJob(s, "job-1").Phase == model.PhaseRunning })
		gate := make(chan struct{})
		h.claimGate.Store(&gate)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			if i%2 == 0 {
				time.Sleep(time.Duration(i%5) * time.Millisecond)
			}
			handle.exit(0)
		}()
		go func() {
			defer wg.Done()
			if i%2 == 1 {
				time.Sleep(time.Duration(i%5) * time.Millisecond)
			}
			if _, err := h.store.Pause(t.Context(), true, time.Now()); err != nil {
				t.Error(err)
			}
			close(gate)
		}()
		wg.Wait()
		job := h.waitTerminal("job-1")
		h.waitWorkers()
		snap := h.snapshot()
		if job.Outcome != model.OutcomeSucceeded && job.Outcome != model.OutcomeCancelled {
			t.Fatalf("iteration %d: job-1 %+v", i, job)
		}
		if j := findJob(snap, "job-2"); j.ClaimedAt != nil || h.proc.launches() != 1 || !snap.CheckoutVerified || !snap.Paused {
			t.Fatalf("iteration %d: following job started: %+v", i, j)
		}
	}
}

// An abort that lands after the next job was claimed cancels that job, and
// the runner's synchronous check keeps it from launching.
func TestAbortAfterHandoffCancelsBeforeLaunch(t *testing.T) {
	reached := make(chan struct{})
	h := newHarness(t, func(o *Options) {
		o.Checkpoint = func(ctx context.Context, id string, cp Checkpoint) {
			if id == "job-2" && cp == CheckpointLaunch {
				close(reached)
				// Hold without observing ctx, as a slow asset check would.
				time.Sleep(20 * time.Millisecond)
			}
		}
		o.CancelPollInterval = time.Hour // Only the synchronous check can see it.
	})
	h.enqueue("job-1")
	h.enqueue("job-2")
	h.activate()
	<-reached
	if id, err := h.store.Pause(t.Context(), true, time.Now()); err != nil || id != "job-2" {
		t.Fatalf("pause: %q %v", id, err)
	}
	if j := h.waitTerminal("job-2"); j.Outcome != model.OutcomeCancelled || j.StartedAt != nil {
		t.Fatalf("job-2: %+v", j)
	}
	if h.proc.launches() != 1 || h.co.count("restore") != 2 {
		t.Fatalf("launches %d restores %d", h.proc.launches(), h.co.count("restore"))
	}
}

func TestStaleMaintenanceLease(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	if _, err := h.store.Pause(ctx, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	owner := model.ProcessIdentity{PID: 99, GroupID: 99, StartID: "5.000001"}
	if err := h.store.AcquireMaintenance(ctx, model.MaintenanceLease{Token: "clean", Owner: owner}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.Resume(ctx); err != nil {
		t.Fatal(err)
	}
	h.enqueue("job-1")

	// A live owner keeps its lease; the worker waits for it.
	h.proc.set(func(p *fakeProcess) {
		p.lookup = func(int) (model.ProcessIdentity, error) { return owner, nil }
	})
	h.activate()
	time.Sleep(50 * time.Millisecond)
	if h.snapshot().Maintenance == nil || h.job("job-1").ClaimedAt != nil {
		t.Fatal("live maintenance lease was released")
	}
	if err := h.r.Recover(ctx, h.reg); !errors.Is(err, ports.ErrRecoveryUnsafe) {
		t.Fatalf("recover while live maintenance holds the queue: %v", err)
	}

	// PID reuse: same PID, different start. The builder must still pass
	// preflight before the lease is released as safe.
	h.proc.set(func(p *fakeProcess) {
		p.lookup = func(int) (model.ProcessIdentity, error) {
			return model.ProcessIdentity{PID: 99, GroupID: 1, StartID: "9.0"}, nil
		}
	})
	if j := h.waitTerminal("job-1"); j.Outcome != model.OutcomeSucceeded {
		t.Fatalf("job-1: %+v", j)
	}
	if h.co.count("preflight") != 2 {
		t.Fatalf("expected a builder preflight before release: %s", h.co.callList())
	}
}

func TestStaleMaintenanceWithUnsafeCheckoutBlocks(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	h.store.Pause(ctx, false, time.Now())
	if err := h.store.AcquireMaintenance(ctx, model.MaintenanceLease{Token: "clean", Owner: model.ProcessIdentity{PID: 5, GroupID: 5, StartID: "1.0"}}); err != nil {
		t.Fatal(err)
	}
	h.co.set(func(c *fakeCheckout) { c.preflight = func() error { return ports.ErrBuilderBusy } })
	if err := h.r.Recover(ctx, h.reg); !errors.Is(err, ports.ErrRecoveryUnsafe) {
		t.Fatalf("recover: %v", err)
	}
	snap := h.snapshot()
	if snap.Maintenance != nil || snap.Block == nil || snap.Block.Maintenance == nil {
		t.Fatalf("expected a maintenance block: %+v", snap)
	}
	h.co.set(func(c *fakeCheckout) { c.preflight = nil })
	if err := h.r.Recover(ctx, h.reg); err != nil {
		t.Fatal(err)
	}
	if snap := h.snapshot(); snap.Block != nil || !snap.CheckoutVerified {
		t.Fatalf("not recovered: %+v", snap)
	}
}

func TestPinSweep(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	h.enqueue("done")
	h.enqueue("cancelled")
	h.enqueue("waiting")
	// Terminal jobs whose refs survived a crash.
	res, _ := h.store.Claim(ctx, "t1", time.Now())
	if res.Job.ID != "done" {
		t.Fatal(res.Job)
	}
	if _, err := h.store.Finalize(ctx, "t1", ports.Completion{Outcome: model.OutcomeFailed, FinishedAt: time.Now(),
		Safety: ports.SafetyResult{CheckoutVerified: true}}); err != nil {
		t.Fatal(err)
	}
	h.store.Cancel(ctx, "cancelled", time.Now())
	h.store.Pause(ctx, false, time.Now())
	h.activate()
	h.waitWorkers()
	if h.repo.pinned("done") || h.repo.pinned("cancelled") || !h.repo.pinned("waiting") {
		t.Fatal("sweep released the wrong refs")
	}
	w := &worker{r: h.r, store: h.store, stateDir: h.dir, reg: h.reg}
	if l := w.readLedger(); l.ReleasedThrough != 2 {
		t.Fatalf("watermark %d", l.ReleasedThrough)
	}
}
