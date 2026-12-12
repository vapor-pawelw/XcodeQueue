package e2e

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// settle gives the worker several poll and recheck intervals to act on
// state it must not act on.
const settle = 600 * time.Millisecond

// TestPauseAtHandoff pauses while job A is restoring the builder, the instant
// before the next claim. Job B must stay queued until resume.
func TestPauseAtHandoff(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.task)
	builderBefore := f.checkoutState(f.builder)
	commit := f.commit(f.task, "app/VERSION", "v-handoff\n", "handoff")

	startedA, releaseA := f.path("a-started"), f.releasePath("a")
	a, _ := f.submit(f.task, nil, fixtureArgv("touch="+startedA, "await="+releaseA))
	ranB := f.path("b-ran")
	b, _ := f.submit(f.task, nil, fixtureArgv("touch="+ranB))
	f.awaitFile(startedA)

	// Hold A in restoration, and detect any claim of B.
	f.hold("restore")
	f.hold("claimed")
	f.release(releaseA)
	if id, want := f.reached("restore"), f.storedJobID(a); id != want {
		t.Fatalf("job %s reached restore, want stored ID %s (%s)", id, want, a)
	}
	if job := f.job(a); job.Phase != "restoring" {
		t.Fatalf("job A at the restore barrier: %+v", job)
	}
	if got := f.checkoutState(f.builder); got.Head != commit {
		t.Fatalf("builder before restoration %+v, want staged %s", got, commit)
	}
	if p := f.ok(f.task, "pause"); strings.TrimSpace(p.stdout) != "Queue paused." {
		t.Fatalf("pause:\n%s", p)
	}
	f.unhold("restore")

	if job, w := f.waitDone(a); job.Outcome != "succeeded" {
		t.Fatalf("job A %+v\n%s", job, w)
	}
	f.eventually("ready_to_edit after the handoff", func() (bool, string) {
		q := f.status()
		return q.ReadyToEdit, f.ok(f.task, "status").stdout
	})
	time.Sleep(settle)
	q := f.status()
	if jb := q.job(b); !q.Paused || q.ActiveJobID != "" || jb.Phase != "queued" || jb.ClaimedAt != nil {
		t.Fatalf("job B was dispatched after the paused handoff: %+v", q)
	}
	if exists(filepath.Join(f.barrier, "reached-claimed-"+b)) || exists(ranB) {
		t.Fatal("job B was claimed while the queue was paused")
	}
	if got := f.checkoutState(f.builder); got != builderBefore {
		t.Fatalf("builder after paused handoff %+v, want %+v", got, builderBefore)
	}

	f.unhold("claimed")
	f.ok(f.task, "resume")
	if job, w := f.waitDone(b); job.Outcome != "succeeded" || !exists(ranB) {
		t.Fatalf("job B after resume %+v\n%s", job, w)
	}
	f.waitRefReleased(a)
	f.waitRefReleased(b)
	f.waitWorkerExit()
	if got := f.checkoutState(f.builder); got != builderBefore {
		t.Fatalf("builder at end %+v, want %+v", got, builderBefore)
	}
}

// TestAbortWithJobWaiting aborts the running job A while job B waits. The
// test exercises both queue-wide and guarded abort.
func TestAbortWithJobWaiting(t *testing.T) {
	t.Run("current active", func(t *testing.T) { abortWithJobWaiting(t, false) })
	t.Run("confirmed job", func(t *testing.T) { abortWithJobWaiting(t, true) })
}

func abortWithJobWaiting(t *testing.T, guarded bool) {
	t.Helper()
	f := newFixture(t)
	f.initQueue(f.task)
	builderBefore := f.checkoutState(f.builder)
	f.commit(f.task, "app/VERSION", "v-abort\n", "abort")

	startedA, signalledA, releaseA := f.path("a-started"), f.path("a-signalled"), f.releasePath("a")
	a, _ := f.submit(f.task, nil, fixtureArgv("onsignal="+signalledA, "touch="+startedA, "await="+releaseA))
	ranB := f.path("b-ran")
	b, _ := f.submit(f.task, nil, fixtureArgv("touch="+ranB))
	f.awaitFile(startedA)
	q := f.status()
	if q.ActiveJobID != a || q.job(a).Phase != "running" || q.job(b).Phase != "queued" {
		t.Fatalf("phases before abort: %+v", q)
	}

	args := []string{"pause", "--abort"}
	if guarded {
		refused := f.run(f.task, "pause", "--abort", "--if-active", b)
		if refused.code != 1 || !strings.Contains(refused.stderr, "active job changed") || f.status().Paused {
			t.Fatalf("guarded abort for a waiting job: %s", refused)
		}
		args = append(args, "--if-active", a)
	}
	p := f.ok(f.task, args...)
	if strings.TrimSpace(p.stdout) != "Queue paused. Cancellation requested for "+a+"." {
		t.Fatalf("pause --abort:\n%s", p)
	}
	jobA, w := f.waitDone(a)
	if jobA.Outcome != "cancelled" || w.code == 0 {
		t.Fatalf("job A %+v\n%s", jobA, w)
	}
	if !exists(signalledA) {
		t.Fatal("job A was not asked to stop")
	}
	if pid := pidFrom(t, signalledA); alive(pid) {
		t.Fatalf("cancelled child %d is alive", pid)
	}
	f.eventually("ready_to_edit after abort", func() (bool, string) {
		q := f.status()
		return q.ReadyToEdit, f.ok(f.task, "status").stdout
	})

	// A second abort with no active job cancels nothing.
	if p := f.ok(f.task, "pause", "--abort"); strings.TrimSpace(p.stdout) != "Queue paused." {
		t.Fatalf("idle pause --abort:\n%s", p)
	}
	time.Sleep(settle)
	q = f.status()
	if jb := q.job(b); !q.Paused || jb.Phase != "queued" || jb.ClaimedAt != nil || jb.Outcome != "" || exists(ranB) {
		t.Fatalf("job B after abort: %+v", q)
	}
	if q.Builder.Health != "healthy" {
		t.Fatalf("builder after abort %+v", q.Builder)
	}
	if got := f.checkoutState(f.builder); got != builderBefore {
		t.Fatalf("builder after abort %+v, want %+v", got, builderBefore)
	}
	f.waitRefReleased(a)
	if f.jobRef(b) == "" {
		t.Fatal("queued job B lost its ref")
	}

	f.ok(f.task, "resume")
	if job, w := f.waitDone(b); job.Outcome != "succeeded" || !exists(ranB) {
		t.Fatalf("job B after resume %+v\n%s", job, w)
	}
	f.ok(f.task, "logs", a) // Cancellation keeps the job's logs readable.
	if q := f.status(); len(q.Jobs) != 2 {
		t.Fatalf("history after abort: %+v", q.Jobs)
	}
	f.waitRefReleased(b)
	f.waitWorkerExit()
}

// TestCancelDuringStagingAndWhileQueued cancels a job held after staging and
// another while it is queued behind a paused queue.
func TestCancelDuringStagingAndWhileQueued(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.task)
	builderBefore := f.checkoutState(f.builder)
	commit := f.commit(f.task, "app/VERSION", "v-staging\n", "staging")

	f.hold("staged")
	ranS := f.path("s-ran")
	s, _ := f.submit(f.task, nil, fixtureArgv("touch="+ranS))
	if id, want := f.reached("staged"), f.storedJobID(s); id != want {
		t.Fatalf("job %s reached staging, want stored ID %s (%s)", id, want, s)
	}
	if job := f.job(s); job.Outcome != "" || job.StartedAt != nil {
		t.Fatalf("job at the staged barrier: %+v", job)
	}
	if got := f.checkoutState(f.builder); got.Head != commit || got.Branch != "" {
		t.Fatalf("builder at the staged barrier %+v, want detached %s", got, commit)
	}

	c := f.ok(f.task, "cancel", s)
	if strings.TrimSpace(c.stdout) != "Cancellation requested for "+s+"." {
		t.Fatalf("cancel during staging:\n%s", c)
	}
	job, w := f.waitDone(s)
	if job.Outcome != "cancelled" || job.StartedAt != nil || job.ExitCode != nil || w.code == 0 {
		t.Fatalf("job cancelled during staging: %+v\n%s", job, w)
	}
	if exists(ranS) {
		t.Fatal("cancelled job launched its command")
	}
	f.unhold("staged")
	f.waitRefReleased(s)
	if q := f.status(); q.Builder.Health != "healthy" || q.ActiveJobID != "" {
		t.Fatalf("queue after cancellation %+v", q)
	}
	if got := f.checkoutState(f.builder); got != builderBefore {
		t.Fatalf("builder after cancellation %+v, want %+v", got, builderBefore)
	}

	// A queued job is cancelled at once and its ref released by the CLI.
	f.ok(f.task, "pause")
	ranQ := f.path("q-ran")
	queued, _ := f.submit(f.task, nil, fixtureArgv("touch="+ranQ))
	if r := f.ok(f.task, "cancel", queued); strings.TrimSpace(r.stdout) != "Job "+queued+" cancelled." {
		t.Fatalf("cancel queued:\n%s", r)
	}
	if ref := f.jobRef(queued); ref != "" {
		t.Fatalf("cancelled queued job keeps ref %s", ref)
	}
	if r := f.refuse(f.task, "cancel", "job-DOESNOTEXIST"); !strings.Contains(r.stderr, "xq status") {
		t.Fatalf("cancel of an unknown job:\n%s", r)
	}
	f.ok(f.task, "resume")

	// The builder is usable afterwards.
	ranN := f.path("n-ran")
	next, _ := f.submit(f.task, nil, fixtureArgv("touch="+ranN))
	if job, w := f.waitDone(next); job.Outcome != "succeeded" || !exists(ranN) {
		t.Fatalf("job after cancellations %+v\n%s", job, w)
	}
	if exists(ranQ) {
		t.Fatal("cancelled queued job ran")
	}
	f.waitRefReleased(next)
	f.waitWorkerExit()
	if got := f.checkoutState(f.builder); got != builderBefore {
		t.Fatalf("builder at end %+v, want %+v", got, builderBefore)
	}
}

// A stale menu item must not start another queue's waiting build, even
// when both repositories have a job with the same public reference.
func TestDispatchGuardAcrossRepositories(t *testing.T) {
	a, b := newFixture(t), newFixture(t)
	a.initQueue(a.task)
	b.initQueue(b.task)
	tokenA, tokenB := a.status().QueueToken, b.status().QueueToken
	if len(tokenA) != 64 || len(tokenB) != 64 || tokenA == tokenB {
		t.Fatalf("unexpected queue tokens %q and %q", tokenA, tokenB)
	}
	for _, op := range []string{"pause", "resume"} {
		before := b.status()
		out := b.run(b.task, op, "--if-queue", tokenA)
		if out.code != 1 || !strings.Contains(out.stderr, "queue changed") || b.status().Paused != before.Paused {
			t.Fatalf("redirected %s was not refused: %+v", op, out)
		}
		if op == "pause" {
			b.ok(b.repo, "pause", "--if-queue", tokenB)
			b.submit(b.task, nil, fixtureArgv("touch="+b.path("ran")))
		}
	}
	if q := b.status(); !q.Paused || q.QueueToken != tokenB || q.job("job-1").Phase != "queued" || exists(b.path("ran")) {
		t.Fatalf("wrong queue was resumed: %+v", q)
	}
	b.ok(b.repo, "resume", "--if-queue", tokenB)
	if job, _ := b.waitDone("job-1"); job.Outcome != "succeeded" || !exists(b.path("ran")) {
		t.Fatalf("matching queue was not resumed: %+v", job)
	}
}
