package runner

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

func TestSnapshotReplayWaitsForStartupAndRetriesFailedHandoff(t *testing.T) {
	h := newHarness(t)
	req := model.JobRequest{
		SourceMode: model.SourceSnapshot, RequestID: "one-request",
		Source: model.Source{Worktree: t.TempDir(), WorkingDir: ".", Commit: jobCommit},
		Argv:   []string{"build"},
	}
	failed := errors.New("no dispatch permission")
	starts := 0
	h.r.deps.Spawner = lockHandoffSpawner{start: func(ctx context.Context, _ *workerLock) error {
		starts++
		if starts == 1 {
			// The v3 write is already visible but startup has not succeeded.
			short, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
			defer cancel()
			activationErr, writeErr := h.r.UpgradeState(short, h.reg, func(context.Context) error {
				t.Fatal("replayed a request before the first handoff settled")
				return nil
			})
			if activationErr != nil || !errors.Is(writeErr, context.DeadlineExceeded) {
				t.Fatalf("concurrent startup: %v, %v", activationErr, writeErr)
			}
		}
		return failed
	}}
	for i, id := range []string{"first", "retry"} {
		var admission ports.Admission
		activationErr, writeErr := h.r.UpgradeState(h.ctx, h.reg, func(ctx context.Context) error {
			var err error
			admission, err = h.store.Enqueue(ctx, id, req, time.Now())
			return err
		})
		if writeErr != nil || !errors.Is(activationErr, failed) || starts != i+1 {
			t.Fatalf("%s: write=%v, activation=%v, starts=%d", id, writeErr, activationErr, starts)
		}
		if admission.Created != (i == 0) || admission.Job.ID != "first" {
			t.Fatalf("%s: unexpected admission: %+v", id, admission)
		}
	}
}

func TestSnapshotAdmissionRechecksV3OwnerAfterWrite(t *testing.T) {
	h := newHarness(t)
	owner, held, err := tryLock(h.dir)
	if err != nil || !held {
		t.Fatalf("reserve worker: held=%t, err=%v", held, err)
	}
	defer owner.release()
	source := t.TempDir()
	job := h.enqueue("first", func(req *model.JobRequest) {
		req.SourceMode, req.Source.Worktree, req.RequestID = model.SourceSnapshot, source, "original"
	})
	if claim, err := h.store.Claim(h.ctx, "active", time.Now()); err != nil || claim.Job == nil {
		t.Fatalf("claim: %+v, %v", claim, err)
	}
	failed := errors.New("replacement did not start")
	h.r.deps.Spawner = lockHandoffSpawner{start: func(context.Context, *workerLock) error { return failed }}
	req := job.Request
	req.Argv = []string{"different"}
	write := func(ctx context.Context) error {
		_, err := h.store.Enqueue(ctx, "second", req, time.Now())
		if err == nil {
			owner.release() // Owner disappeared just before activation.
		}
		return err
	}
	if activationErr, err := h.r.UpgradeState(h.ctx, h.reg, write); activationErr != nil || !errors.Is(err, ports.ErrRequestConflict) {
		t.Fatalf("lost request conflict on busy v3 queue: activation=%v, write=%v", activationErr, err)
	}
	req.RequestID = "another"
	if activationErr, err := h.r.UpgradeState(h.ctx, h.reg, write); !errors.Is(activationErr, failed) || err != nil {
		t.Fatalf("lost activation failure on busy v3 queue: activation=%v, write=%v", activationErr, err)
	}
}

func TestSnapshotUpgradeRechecksAfterRequesterDisappears(t *testing.T) {
	h := newHarness(t, func(o *Options) {
		o.IdleTimeout = time.Hour
		o.ActivateTimeout = 60 * time.Millisecond // The write outlasts a client's startup wait.
		o.LockRetry = 100 * time.Millisecond
	})
	write := prepareSnapshotHandoff(t, h)
	h.enqueue("head")
	exited, err := h.Spawn(h.ctx, h.reg)
	if err != nil {
		t.Fatal(err)
	}
	h.waitTerminal("head")
	startup, err := h.r.waitForStartup(h.ctx, h.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer startup.release()
	lock, err := h.r.lockForUpgrade(h.ctx, h.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.release()
	// No worker may dispatch while the requester owns the queue. A recheck
	// before startup settles would see nothing and miss the upcoming write.
	select {
	case err := <-exited:
		t.Fatalf("idle worker skipped its post-startup recheck: %v", err)
	case <-time.After(2 * h.r.opts.LockRetry):
	}
	if err := write(h.ctx); err != nil {
		t.Fatal(err)
	}
	lock.release()
	startup.release() // Requester vanished before it could start a child.
	if job := h.waitTerminal("snapshot"); job.Outcome != model.OutcomeSucceeded || h.proc.launches() != 2 {
		t.Fatalf("lost or duplicated work after idle release: %+v, launches=%d", job, h.proc.launches())
	}
}

func TestSnapshotUpgradeWaitsForActiveJobAndPreservesPausedDeadline(t *testing.T) {
	var expire atomic.Bool
	h := newHarness(t, func(o *Options) {
		o.LockRetry = 30 * time.Millisecond
		o.Now = func() time.Time {
			if expire.Load() {
				return time.Now().Add(2 * time.Hour)
			}
			return time.Now()
		}
	})
	write := prepareSnapshotHandoff(t, h)
	h.r.deps.Spawner = lockHandoffSpawner{start: h.serveInherited}
	h.proc.set(func(p *fakeProcess) { p.behave = waitForever })
	h.enqueue("head")
	if _, err := h.Spawn(h.ctx, h.reg); err != nil {
		t.Fatal(err)
	}
	running := h.proc.handle(0)
	refuse := func() {
		t.Helper()
		activationErr, writeErr := h.r.UpgradeState(h.ctx, h.reg, func(context.Context) error {
			t.Fatal("upgraded with live work")
			return nil
		})
		if activationErr != nil || writeErr == nil || !strings.Contains(writeErr.Error(), "worker still owns") {
			t.Fatalf("refusal: %v, %v", activationErr, writeErr)
		}
	}
	refuse()
	if _, err := h.store.Pause(h.ctx, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	h.enqueue("deadline", func(req *model.JobRequest) { req.WaitTimeout = time.Hour })
	running.exit(0)
	if j := h.waitTerminal("head"); j.Outcome != model.OutcomeSucceeded {
		t.Fatalf("upgrade interrupted the running job: %+v", j)
	}
	if activationErr, err := h.r.UpgradeState(h.ctx, h.reg, write); activationErr != nil || err != nil {
		t.Fatalf("paused deadline handoff: activation=%v, write=%v", activationErr, err)
	}
	expire.Store(true)
	if j := h.waitTerminal("deadline"); j.Outcome != model.OutcomeTimedOut || j.ClaimedAt != nil {
		t.Fatalf("deadline supervision lost: %+v", j)
	}
	h.waitWorkers()
	if snap := h.snapshot(); !snap.Paused || !snap.HasSnapshots() || h.proc.launches() != 1 || h.repo.pinned("deadline") || !h.repo.pinned("snapshot") {
		t.Fatalf("unexpected state after handoff: %+v", snap)
	}
}

// The requester's deferred reactivation cannot help when it dies after
// acquiring both locks. The deadline worker's recheck must cover that gap.
func TestInterruptedSnapshotUpgradeKeepsPausedDeadline(t *testing.T) {
	var expire atomic.Bool
	h := newHarness(t, func(o *Options) {
		o.Now = func() time.Time {
			if expire.Load() {
				return time.Now().Add(2 * time.Hour)
			}
			return time.Now()
		}
	})
	if _, err := h.store.Pause(h.ctx, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	h.enqueue("waiting", waitForHour)
	h.activate()
	startup, err := h.r.waitForStartup(h.ctx, h.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer startup.release()
	lock, err := h.r.lockForUpgrade(h.ctx, h.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.release()
	expire.Store(true)
	lock.release()
	startup.release() // No handoff and no new activation.
	h.waitWorkers()
	if j := h.job("waiting"); j.Outcome != model.OutcomeTimedOut || j.ClaimedAt != nil ||
		!h.snapshot().Paused || h.proc.launches() != 0 || h.repo.pinned(j.ID) {
		t.Fatalf("interrupted handoff did not preserve the deadline: %+v", j)
	}
}
