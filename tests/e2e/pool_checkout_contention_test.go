package e2e

import (
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestBuilderPoolSnapshotWaitsForBriefCheckoutLock(t *testing.T) {
	f := newFixture(t)
	f.initPool()
	f.ok(f.task, "pause")
	f.hold("launch")
	versions := []string{"first", "second"}
	var jobs []string
	for _, version := range versions {
		writeFile(t, filepath.Join(f.task, "app", "VERSION"), version)
		job, _ := f.submit(f.task, []string{"--snapshot", "--isolated"},
			fixtureArgv("read=app/VERSION", "record="+f.path(version)))
		jobs = append(jobs, job)
	}
	f.ok(f.task, "resume")
	for _, job := range jobs {
		f.awaitFile(filepath.Join(f.barrier, "reached-launch-"+f.storedJobID(job)))
	}

	// Simulate a descriptor surviving the previous checkout operation just
	// as slot 2 enters its final snapshot verification.
	lock, err := os.Open(filepath.Join(f.stateDir, "slot-2.checkout.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	f.unhold("launch")
	time.Sleep(60 * time.Millisecond)
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}

	for i, job := range jobs {
		if result, out := f.waitDone(job); result.Outcome != "succeeded" {
			t.Fatalf("snapshot %s failed: %s", job, out)
		}
		version := versions[i]
		if got := f.record(f.path(version)).Reads["app/VERSION"]; got != version {
			t.Fatalf("snapshot %s read %q, want %q", job, got, version)
		}
	}
	f.ok(f.task, "pause")
	if status := f.poolStatus(); !status.ReadyToEdit || status.DispatchHeld {
		t.Fatalf("pool did not return to idle: %+v", status)
	}
}

// Keep Git's copy of the slot lock open until stdin reaches EOF.
func (f *fixture) holdCheckoutInGit(slot string) func() {
	f.t.Helper()
	lock, err := os.Open(filepath.Join(f.stateDir, slot+".checkout.lock"))
	if err != nil {
		f.t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.t.Fatal(err)
	}
	cmd := f.command(f.t.Context(), f.repo, nil, "git", "hash-object", "--stdin")
	cmd.ExtraFiles = []*os.File{lock}
	input, err := cmd.StdinPipe()
	if err != nil {
		f.t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		f.t.Fatal(err)
	}
	return sync.OnceFunc(func() {
		input.Close()
		if err := cmd.Wait(); err != nil {
			f.t.Errorf("git hash-object: %v", err)
		}
	})
}

func TestBuilderPoolCanceledPreflightHoldsDispatchForGit(t *testing.T) {
	f := newFixture(t)
	f.initPool()
	gate := f.releasePath("first")
	first, _ := f.submit(f.repo, []string{"--isolated"},
		fixtureArgv("touch="+f.path("first-running"), "await="+gate))
	f.awaitFile(f.path("first-running"))
	f.hold("claimed")
	second, _ := f.submit(f.repo, []string{"--isolated"}, fixtureArgv("touch="+f.path("second-running")))
	f.awaitFile(filepath.Join(f.barrier, "reached-claimed-"+f.storedJobID(second)))
	next, _ := f.submit(f.repo, nil, fixtureArgv("touch="+f.path("exclusive-ran")))
	if status := f.poolStatus(); status.Builders[1].ActiveJobID != second {
		t.Fatalf("second job did not claim slot 2: %+v", status)
	}
	releaseGit := f.holdCheckoutInGit("slot-2")
	defer releaseGit()
	f.ok(f.repo, "pause")
	f.unhold("claimed")
	f.ok(f.repo, "cancel", second)
	if job, _ := f.waitDone(second); job.Outcome != "cancelled" || job.StartedAt != nil || exists(f.path("second-running")) {
		t.Fatalf("second job was not canceled before launch: %+v", job)
	}
	assertHeld := func(paused bool) {
		t.Helper()
		status := f.poolStatus()
		slot := status.Builders[1]
		if status.Paused != paused || !status.DispatchHeld || status.ReadyToEdit || slot.CheckoutVerified || slot.BlockReason == nil ||
			slot.BlockReason.Code != "checkout_activity_unverified" || f.job(next).Phase != "queued" || exists(f.path("exclusive-ran")) {
			t.Fatalf("canceled preflight lost its checkout hold: %+v", status)
		}
	}
	assertHeld(true)
	f.release(gate)
	if job, _ := f.waitDone(first); job.Outcome != "succeeded" {
		t.Fatalf("unrelated active job: %+v", job)
	}
	f.waitWorkerExit()
	assertHeld(true) // Even with no active jobs, the paused pool is unsafe to edit.
	f.ok(f.repo, "resume")
	f.refuse(f.repo, "recover")
	if !f.checkoutLockHeld("slot-2") {
		t.Fatal("cancellation or recovery released Git's lock")
	}
	assertHeld(false)
	releaseGit()
	assertHeld(false) // Git's exit alone cannot clear the durable block.
	f.ok(f.repo, "recover")
	if job, _ := f.waitDone(next); job.Outcome != "succeeded" || !exists(f.path("exclusive-ran")) {
		t.Fatalf("exclusive successor after recovery: %+v", job)
	}
	f.ok(f.repo, "pause")
	if status := f.poolStatus(); !status.ReadyToEdit || status.DispatchHeld {
		t.Fatalf("pool after recovery: %+v", status)
	}
}
