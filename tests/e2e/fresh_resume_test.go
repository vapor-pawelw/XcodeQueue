package e2e

import (
	"os"
	"strings"
	"testing"
)

func TestFreshResumeTakesOverWaitingJobs(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.task)
	before := f.checkoutState(f.builder)
	f.refuse(f.task, "resume", "--fresh-worker") // Never take over enabled dispatch.
	f.ok(f.task, "pause")
	token := f.status().QueueToken
	f.commit(f.task, "app/VERSION", "queued\n", "pin the pending revision")
	started, release := f.path("started"), f.releasePath("first")
	id, _ := f.submit(f.task, []string{"--wait-timeout", "2m"}, fixtureArgv(
		"touch="+started, "await="+release, "read=app/VERSION", "record="+f.path("first.json")))
	pid := f.workerPID()
	queued := f.job(id)
	if pid <= 0 || !alive(pid) || queued.Phase != "queued" || f.jobRef(id) != queued.Commit {
		t.Fatalf("missing paused timer or pin: pid %d, %+v", pid, queued)
	}
	f.commit(f.task, "app/VERSION", "later\n", "move on after admission")
	next, _ := f.submit(f.task, nil, fixtureArgv("touch="+f.path("second")))
	for _, args := range [][]string{
		{"resume", "--fresh-worker", "--if-queue", "another-queue"},
		{"resume", "--fresh-worker=false"},
	} {
		f.refuse(f.task, args...)
		if !f.status().Paused || f.workerPID() != pid {
			t.Fatal("refusal changed the queue or displaced its deadline worker")
		}
	}
	f.ok(f.repo, "resume", "--if-queue", token, "--fresh-worker")
	f.awaitFile(started)
	if got := f.workerPID(); got <= 0 || got == pid {
		t.Fatalf("worker handoff did not take place: before %d after %d", pid, got)
	}
	if q := f.status(); q.Paused || q.ActiveJobID != id || len(q.Jobs) != 2 || q.job(next).Phase != "queued" {
		t.Fatalf("lost FIFO or duplicated work: %+v", q)
	}
	f.ok(f.task, "pause")
	f.refuse(f.task, "resume", "--fresh-worker") // Active build.
	if q := f.status(); !q.Paused || q.ActiveJobID != id {
		t.Fatalf("fresh resume disturbed an active build: %+v", q)
	}
	f.release(release)
	if j, _ := f.waitDone(id); j.Outcome != "succeeded" || j.Commit != queued.Commit || !j.AdmittedAt.Equal(queued.AdmittedAt) {
		t.Fatalf("the original admission did not finish: %+v", j)
	}
	if got := f.record(f.path("first.json")).Reads["app/VERSION"]; got != "queued\n" {
		t.Fatalf("built the wrong revision: %q", got)
	}
	f.waitWorkerExit()
	f.ok(f.repo, "resume", "--fresh-worker")
	if j, _ := f.waitDone(next); j.Outcome != "succeeded" || !exists(f.path("second")) {
		t.Fatalf("untimed successor: %+v", j)
	}
	f.waitRefReleased(id)
	f.waitRefReleased(next)
	if f.checkoutState(f.builder) != before {
		t.Fatal("builder was not restored")
	}
}

func TestFreshResumeRequiresReadiness(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.task)
	f.ok(f.task, "pause")
	f.ok(f.task, "resume", "--fresh-worker")
	if held, err := lockHeld(f.stateDir); err != nil || held || f.status().Paused {
		t.Fatalf("empty resume started a worker or kept pause: %v, %v", held, err)
	}

	f.ok(f.task, "pause")
	evidence := f.path("runs")
	id, _ := f.submit(f.task, nil, []string{"/bin/sh", "-c", `echo ran >> "$1"`, "build", evidence})
	f.waitWorkerExit()
	original := f.jobRef(id)
	failed := f.runEnv(f.task, []string{"XQ_TEST_IDLE_TIMEOUT=invalid"}, "resume", "--fresh-worker")
	if failed.code == 0 || !strings.Contains(failed.stderr, "acknowledge") || !f.status().Paused ||
		f.job(id).Phase != "queued" || exists(evidence) || original == "" || f.jobRef(id) != original {
		t.Fatalf("failed startup changed pause, pin or job: %s", failed)
	}
	f.ok(f.task, "resume", "--fresh-worker")
	if j, _ := f.waitDone(id); j.Outcome != "succeeded" {
		t.Fatalf("retry failed: %+v", j)
	}
	if data, err := os.ReadFile(evidence); err != nil || string(data) != "ran\n" {
		t.Fatalf("expected exactly one launch, got %q: %v", data, err)
	}
}

func TestFreshResumeRefusesBusyPoolCheckout(t *testing.T) {
	f := newFixture(t)
	f.initPool()
	f.ok(f.repo, "pause")
	id, _ := f.submit(f.task, []string{"--wait-timeout", "2m", "--isolated"}, fixtureArgv("touch="+f.path("ran")))
	timer := f.workerPID()
	release := f.holdCheckoutInGit("slot-2")
	defer release()
	f.refuse(f.task, "resume", "--fresh-worker")
	if !f.poolStatus().Paused || f.job(id).Phase != "queued" || !f.checkoutLockHeld("slot-2") || timer <= 0 || f.workerPID() != timer {
		t.Fatal("queue was resumed with Git holding the other slot")
	}
	release()
	f.ok(f.repo, "resume", "--fresh-worker")
	if j, _ := f.waitDone(id); j.Outcome != "succeeded" || !exists(f.path("ran")) {
		t.Fatalf("pooled job did not run: %+v", j)
	}
	f.waitRefReleased(id)
	// A yielding worker performs its post-release check without owning
	// worker.lock. Wait for that process too, not just for the lock.
	f.eventually("previous deadline worker exited", func() (bool, string) {
		return !alive(timer), "old worker still finishing the handoff"
	})
}
