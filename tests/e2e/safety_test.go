package e2e

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestWorkerDeathKeepsBuilderBlocked kills the detached worker with SIGKILL
// after it journaled the child's identity. The child keeps running. The next
// worker and xq recover inspect it without signalling it and keep the
// builder blocked until it exits.
func TestWorkerDeathKeepsBuilderBlocked(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.task)
	builderBefore := f.checkoutState(f.builder)
	commit := f.commit(f.task, "app/VERSION", "v-death\n", "death")

	started, finished, release := f.path("a-started"), f.path("a-finished"), f.releasePath("a")
	a, _ := f.submit(f.task, nil, fixtureArgv("touch="+started, "await="+release, "touch="+finished))
	f.awaitFile(started)
	child := pidFrom(t, started)
	storedID := f.storedJobID(a)
	// Kill only after the durable journal names the child, so recovery has
	// a recorded identity to inspect.
	f.eventually("journaled process identity", func() (bool, string) {
		job, pid := f.stateJournal()
		return job == storedID && pid == child, job
	})

	worker := f.workerPID()
	if worker <= 0 || !alive(worker) {
		t.Fatalf("worker PID %d is not alive", worker)
	}
	f.logf("SIGKILL worker %d", worker)
	if err := syscall.Kill(worker, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	f.waitWorkerExit()
	if !alive(child) {
		t.Fatal("the child died with the worker")
	}
	q := f.status()
	if q.ActiveJobID != a || q.ReadyToEdit || q.job(a).Outcome != "" {
		t.Fatalf("status after worker death: %+v", q)
	}

	// A new submission starts a worker, which recovers the stale lease.
	ranB := f.path("b-ran")
	b, _ := f.submit(f.task, nil, fixtureArgv("touch="+ranB))
	f.eventually("process_live block", func() (bool, string) {
		q = f.status()
		return q.Builder.BlockReason != nil, f.ok(f.task, "status").stdout
	})
	jobA := q.job(a)
	if q.Builder.Health != "blocked" || q.Builder.BlockReason.Code != "process_live" {
		t.Fatalf("builder after recovery with a live child: %+v", q.Builder)
	}
	if jobA.Outcome != "failed" || jobA.Diagnostic == nil || jobA.Diagnostic.Code != "worker_interrupted" {
		t.Fatalf("job A after recovery: %+v", jobA)
	}
	time.Sleep(settle)
	if jb := f.job(b); jb.Phase != "queued" || jb.ClaimedAt != nil || exists(ranB) {
		t.Fatalf("job B dispatched while blocked: %+v", jb)
	}
	if got := f.checkoutState(f.builder); got.Head != commit || got.Branch != "" {
		t.Fatalf("builder was changed while the child was live: %+v", got)
	}
	if f.jobRef(a) != commit {
		t.Fatal("job A ref was released while its child was live")
	}

	// Explicit recovery refuses and never signals the child.
	r := f.refuse(f.task, "recover")
	if !strings.Contains(r.stderr, "still running") {
		t.Fatalf("recover with a live child:\n%s", r)
	}
	doctor := f.run(f.task, "doctor", "--json")
	var report struct {
		Diagnostics []diagnostic `json:"diagnostics"`
	}
	if err := json.Unmarshal([]byte(doctor.stdout), &report); doctor.code == 0 || err != nil ||
		len(report.Diagnostics) == 0 || report.Diagnostics[0].Code != "process_live" {
		t.Fatalf("doctor while blocked (%v):\n%s", err, doctor)
	}
	if !alive(child) || exists(finished) {
		t.Fatal("recovery stopped the child")
	}

	f.release(release)
	f.awaitFile(finished)
	f.eventually("child exit", func() (bool, string) { return !alive(child), "alive" })
	f.eventually("successful recovery", func() (bool, string) {
		r := f.run(f.task, "recover")
		return r.code == 0 && strings.Contains(r.stdout, "Recovery checks passed."), r.String()
	})
	if job, w := f.waitDone(b); job.Outcome != "succeeded" || !exists(ranB) {
		t.Fatalf("job B after recovery %+v\n%s", job, w)
	}
	if q := f.status(); q.Builder.Health != "healthy" || q.job(a).Outcome != "failed" {
		t.Fatalf("queue after recovery %+v", q)
	}
	f.waitRefReleased(a)
	f.waitRefReleased(b)
	f.waitWorkerExit()
	if got := f.checkoutState(f.builder); got != builderBefore {
		t.Fatalf("builder after recovery %+v, want %+v", got, builderBefore)
	}
}

// TestUnsafeRestorePreservesUserEdit edits a tracked file in the main
// worktree builder while a job runs. Restoration must not discard it, and
// the builder stays blocked until the user resolves it and runs recover.
func TestUnsafeRestorePreservesUserEdit(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.task, "--use-main-worktree")
	repoBefore := f.checkoutState(f.repo)
	commit := f.commit(f.task, "app/VERSION", "v-unsafe\n", "unsafe")

	started, release := f.path("a-started"), f.releasePath("a")
	a, _ := f.submit(f.task, nil, fixtureArgv("touch="+started, "await="+release))
	f.awaitFile(started)
	userEdit := "edited in the builder during a job\n"
	writeFile(t, filepath.Join(f.repo, "README.md"), userEdit)
	f.release(release)

	f.eventually("restore_failed block", func() (bool, string) {
		q := f.status()
		return q.Builder.BlockReason != nil && q.job(a).Outcome != "", f.ok(f.task, "status").stdout
	})
	q := f.status()
	if q.Builder.Health != "blocked" || q.Builder.BlockReason.Code != "restore_failed" || q.ReadyToEdit {
		t.Fatalf("builder after unsafe restore %+v", q)
	}
	if job := q.job(a); job.ExitCode == nil || *job.ExitCode != 0 {
		t.Fatalf("job A %+v", job)
	}
	assertUnresolved := func(when string) {
		t.Helper()
		if got := readFile(t, filepath.Join(f.repo, "README.md")); got != userEdit {
			t.Fatalf("%s: user edit replaced with %q", when, got)
		}
		if got := f.checkoutState(f.repo); got.Head != commit || got.Branch != "" {
			t.Fatalf("%s: builder checkout %+v, want detached %s", when, got, commit)
		}
		if main := f.git(f.repo, "rev-parse", "refs/heads/main"); main != repoBefore.Head {
			t.Fatalf("%s: main moved to %s", when, main)
		}
		if f.jobRef(a) != commit {
			t.Fatalf("%s: job A ref released while blocked", when)
		}
	}
	assertUnresolved("after the job")

	ranB := f.path("b-ran")
	b, _ := f.submit(f.task, nil, fixtureArgv("touch="+ranB))
	f.refuse(f.task, "recover")
	f.refuse(f.task, "doctor")
	time.Sleep(settle)
	if jb := f.job(b); jb.Phase != "queued" || jb.ClaimedAt != nil || exists(ranB) {
		t.Fatalf("job B dispatched while blocked: %+v", jb)
	}
	assertUnresolved("after refused recovery")

	// The user keeps a copy, discards the edit, and recovers.
	saved := f.path("user-edit.txt")
	writeFile(t, saved, readFile(t, filepath.Join(f.repo, "README.md")))
	f.git(f.repo, "checkout", "--", "README.md")
	f.ok(f.task, "recover")
	if job, w := f.waitDone(b); job.Outcome != "succeeded" || !exists(ranB) {
		t.Fatalf("job B after recovery %+v\n%s", job, w)
	}
	f.waitRefReleased(a)
	f.waitRefReleased(b)
	f.waitWorkerExit()
	if got := f.checkoutState(f.repo); got != repoBefore {
		t.Fatalf("main worktree after recovery %+v, want %+v", got, repoBefore)
	}
}

// TestUnsafeRestoreMovedBranch moves the builder's original branch during a
// job. Restoration refuses to check out the moved branch.
func TestUnsafeRestoreMovedBranch(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.task, "--use-main-worktree")
	repoBefore := f.checkoutState(f.repo)
	commit := f.commit(f.task, "app/VERSION", "v-moved\n", "moved")

	started, release := f.path("a-started"), f.releasePath("a")
	a, _ := f.submit(f.task, nil, fixtureArgv("touch="+started, "await="+release))
	f.awaitFile(started)
	f.git(f.task, "update-ref", "refs/heads/main", commit, repoBefore.Head)
	f.release(release)

	f.eventually("restore_failed block", func() (bool, string) {
		q := f.status()
		return q.Builder.BlockReason != nil && q.job(a).Outcome != "", f.ok(f.task, "status").stdout
	})
	q := f.status()
	if q.Builder.BlockReason.Code != "restore_failed" || !strings.Contains(q.Builder.BlockReason.Message, "moved") {
		t.Fatalf("builder after moved branch %+v", q.Builder)
	}
	if got := f.checkoutState(f.repo); got.Head != commit || got.Branch != "" || got.Status != "" {
		t.Fatalf("builder checkout %+v", got)
	}
	f.refuse(f.task, "recover")
	if main := f.git(f.repo, "rev-parse", "refs/heads/main"); main != commit {
		t.Fatalf("recovery changed the moved branch to %s", main)
	}

	f.git(f.task, "update-ref", "refs/heads/main", repoBefore.Head, commit)
	f.ok(f.task, "recover")
	if got := f.checkoutState(f.repo); got != repoBefore {
		t.Fatalf("main worktree after recovery %+v, want %+v", got, repoBefore)
	}
	if q := f.status(); q.Builder.Health != "healthy" {
		t.Fatalf("builder after recovery %+v", q.Builder)
	}
	f.waitRefReleased(a)
	f.waitWorkerExit()
}

// TestNestedRunRefused submits xq run from inside a queued job. The nested
// client refuses before touching the queue, and the outer job completes.
func TestNestedRunRefused(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.task)
	builderBefore := f.checkoutState(f.builder)
	nested, nestedRan := f.path("nested.json"), f.path("nested-ran")
	outer, _ := f.submit(f.task, nil, fixtureArgv("run="+nested, "xq", "run", "--", fixtureBinary, "touch="+nestedRan))

	if job, w := f.waitDone(outer); job.Outcome != "succeeded" {
		t.Fatalf("outer job %+v\n%s", job, w)
	}
	var res struct {
		Exit   int    `json:"exit"`
		Stdout string `json:"stdout"`
		Stderr string `json:"stderr"`
	}
	if err := json.Unmarshal([]byte(readFile(t, nested)), &res); err != nil {
		t.Fatal(err)
	}
	if res.Exit == 0 || res.Stdout != "" || !strings.Contains(res.Stderr, "already inside a queued job") {
		t.Fatalf("nested xq run: %+v", res)
	}
	f.waitRefReleased(outer)
	f.waitWorkerExit()
	q := f.status()
	if len(q.Jobs) != 1 || q.Builder.Health != "healthy" || q.Paused || q.ActiveJobID != "" {
		t.Fatalf("queue after nested refusal %+v", q)
	}
	if refs := f.queueRefs(); refs != "" {
		t.Fatalf("nested submission left refs: %s", refs)
	}
	if exists(nestedRan) {
		t.Fatal("nested command ran")
	}
	f.ok(f.task, "doctor")
	if got := f.checkoutState(f.builder); got != builderBefore {
		t.Fatalf("builder %+v, want %+v", got, builderBefore)
	}
	// The queue still admits and runs work.
	ran := f.path("after-ran")
	after, _ := f.submit(f.task, nil, fixtureArgv("touch="+ran))
	if job, _ := f.waitDone(after); job.Outcome != "succeeded" || job.Sequence != 2 || !exists(ran) {
		t.Fatalf("job after nested refusal %+v", job)
	}
	f.waitRefReleased(after)
	f.waitWorkerExit()
}
