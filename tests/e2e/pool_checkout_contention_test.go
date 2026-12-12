package e2e

import (
	"os"
	"path/filepath"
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
