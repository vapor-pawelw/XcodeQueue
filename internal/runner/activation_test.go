package runner

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

func TestWorkerReactivation(t *testing.T) {
	h := newHarness(t)
	h.enqueue("job-1")
	h.activate()
	h.waitTerminal("job-1")
	h.waitWorkers() // Idle exit after IdleTimeout.
	if held, _ := lockHeld(h.dir); held {
		t.Fatal("idle worker kept the lock")
	}
	h.enqueue("job-2")
	h.activate()
	if j := h.waitTerminal("job-2"); j.Outcome != model.OutcomeSucceeded {
		t.Fatalf("job-2: %+v", j)
	}
	if n := h.spawns.Load(); n != 2 {
		t.Fatalf("spawned %d workers, want 2", n)
	}
}

func TestConcurrentActivationCoalesces(t *testing.T) {
	h := newHarness(t)
	var mu sync.Mutex
	inside := 0
	h.proc.set(func(p *fakeProcess) {
		p.behave = func(f *fakeHandle) {
			mu.Lock()
			inside++
			if inside > 1 {
				t.Error("two jobs ran at once")
			}
			mu.Unlock()
			time.Sleep(5 * time.Millisecond)
			mu.Lock()
			inside--
			mu.Unlock()
			f.exit(0)
		}
	})
	const n = 12
	var wg sync.WaitGroup
	for i := range n {
		id := "job-" + string(rune('a'+i))
		h.enqueue(id)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := h.r.Activate(t.Context(), h.reg); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	snap := h.waitFor("all jobs", func(s model.QueueSnapshot) bool {
		for _, j := range s.Jobs {
			if j.Outcome == "" {
				return false
			}
		}
		return true
	})
	var last uint64
	h.proc.mu.Lock()
	specs := append([]ports.ProcessSpec(nil), h.proc.specs...)
	h.proc.mu.Unlock()
	for i, spec := range specs {
		job := findJob(snap, spec.Log.JobID)
		if job.Sequence <= last {
			t.Fatalf("launch %d out of FIFO order", i)
		}
		last = job.Sequence
	}
	if h.proc.launches() != n {
		t.Fatalf("launched %d jobs, want %d", h.proc.launches(), n)
	}
}

// An activation that observes the lock just before an idle worker releases
// it spawns nothing; the worker's post-release recheck picks up the job.
func TestActivationBeforeIdleRelease(t *testing.T) {
	h := newHarness(t)
	release := make(chan struct{})
	decided := make(chan struct{}, 1)
	var once sync.Once
	h.r.hooks.beforeRelease = func() {
		once.Do(func() {
			decided <- struct{}{}
			<-release
		})
	}
	h.activate()
	<-decided // The worker is idle and about to exit while holding the lock.
	h.enqueue("job-1")
	h.activate()
	if n := h.spawns.Load(); n != 1 {
		t.Fatalf("activation spawned while the lock was held: %d", n)
	}
	close(release)
	if j := h.waitTerminal("job-1"); j.Outcome != model.OutcomeSucceeded {
		t.Fatalf("job-1: %+v", j)
	}
	h.waitWorkers()
	if n := h.spawns.Load(); n != 1 {
		t.Fatalf("spawned %d workers", n)
	}
}

// An activation between the release and the recheck spawns a new worker;
// exactly one of them dispatches the job.
func TestActivationAfterIdleRelease(t *testing.T) {
	h := newHarness(t)
	release := make(chan struct{})
	released := make(chan struct{}, 1)
	var once sync.Once
	h.r.hooks.afterRelease = func() {
		once.Do(func() {
			released <- struct{}{}
			<-release
		})
	}
	h.activate()
	<-released
	h.enqueue("job-1")
	h.activate() // Lock free: spawns a second worker.
	if n := h.spawns.Load(); n != 2 {
		t.Fatalf("spawned %d workers, want 2", n)
	}
	close(release) // The first worker's recheck races the new worker.
	if j := h.waitTerminal("job-1"); j.Outcome != model.OutcomeSucceeded {
		t.Fatalf("job-1: %+v", j)
	}
	h.waitWorkers()
	if h.proc.launches() != 1 {
		t.Fatalf("job launched %d times", h.proc.launches())
	}
}

// Repeated release and activation never strands an admitted job.
func TestIdleExitRaceStress(t *testing.T) {
	h := newHarness(t, func(o *Options) { o.IdleTimeout = time.Millisecond })
	for i := range 25 {
		id := "job-" + string(rune('a'+i))
		h.enqueue(id)
		h.activate()
		if j := h.waitTerminal(id); j.Outcome != model.OutcomeSucceeded {
			t.Fatalf("%s: %+v", id, j)
		}
		if i%3 == 0 {
			h.waitWorkers()
		}
	}
}

type failingSpawner struct{ err error }

func (f failingSpawner) Spawn(context.Context, model.Registration) (<-chan error, error) {
	ch := make(chan error, 1)
	ch <- f.err
	return ch, nil
}

func TestActivateReportsWorkerFailure(t *testing.T) {
	h := newHarness(t)
	h.enqueue("job-1")
	h.r.deps.Spawner = failingSpawner{err: os.ErrPermission}
	err := h.r.Activate(t.Context(), h.reg)
	if err == nil || !isWorkerUnavailable(err) {
		t.Fatalf("activate: %v", err)
	}
	if j := h.job("job-1"); j.Phase != model.PhaseQueued {
		t.Fatalf("admitted job changed: %+v", j)
	}
	// A clean exit (nothing to do, or another worker won) is success.
	h.r.deps.Spawner = failingSpawner{}
	if err := h.r.Activate(t.Context(), h.reg); err != nil {
		t.Fatal(err)
	}
}

func isWorkerUnavailable(err error) bool {
	return err != nil && errorsIs(err, ports.ErrWorkerUnavailable)
}

func TestPausedOrBlockedWorkerExitsAndWaitTimeoutExpires(t *testing.T) {
	h := newHarness(t, func(o *Options) { o.IdleTimeout = time.Hour })
	if _, err := h.store.Pause(t.Context(), false, time.Now()); err != nil {
		t.Fatal(err)
	}
	h.enqueue("plain")
	h.activate()
	h.waitWorkers() // Paused with nothing to expire: exits without lingering.

	h.enqueue("deadline", func(r *model.JobRequest) { r.WaitTimeout = 50 * time.Millisecond })
	h.activate()
	job := h.waitTerminal("deadline")
	if job.Outcome != model.OutcomeTimedOut || h.repo.pinned("deadline") {
		t.Fatalf("expired job: %+v pinned=%v", job, h.repo.pinned("deadline"))
	}
	h.waitWorkers()
	if j := h.job("plain"); j.Phase != model.PhaseQueued {
		t.Fatalf("paused job dispatched: %+v", j)
	}
}
