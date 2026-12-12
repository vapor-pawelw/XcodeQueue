package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestSingleBuilderUpgradeFromReleasedCLI(t *testing.T) {
	old := releasedV1Binary(t)
	t.Run("idle with queued work", func(t *testing.T) {
		f := newFixture(t)
		current := f.xq
		f.xq = old
		f.initQueue(f.repo)
		f.ok(f.task, "pause")
		id, _ := f.submit(f.task, nil, fixtureArgv("say=queued on v1"))
		f.waitWorkerExit()
		f.xq = current
		path := filepath.Join(f.stateDir, "registration.json")
		lock := filepath.Join(f.stateDir, "slot-1.checkout.lock")
		before := readFile(t, path)
		f.ok(f.task, "status", "--json")
		f.ok(f.task, "doctor", "--json")
		f.ok(f.task, "recover")
		f.ok(f.task, "init")
		if exists(lock) || readFile(t, path) != before {
			t.Fatal("inspection, recovery or re-init enrolled an unbound builder")
		}
		f.ok(f.task, "resume")
		if job, _ := f.waitDone(id); job.Outcome != "succeeded" {
			t.Fatalf("queued v1 job lost during upgrade: %+v", job)
		}
		f.ok(f.task, "pause")
		f.waitWorkerExit()
		assertStateVersion(t, f, 1)
		bound := readFile(t, path)
		if !exists(lock) || !strings.Contains(bound, `"builder_identity"`) || bound == before {
			t.Fatal("first safe dispatch did not bind the legacy checkout")
		}
		if r := f.runBinary(f.task, nil, old, "status", "--json"); r.code != 0 || !strings.Contains(r.stdout, id) {
			t.Fatalf("v1 client cannot read upgraded registration and history: %s", r)
		}

		// Promotion must keep the original lock and job history.
		info, err := os.Stat(lock)
		if err != nil {
			t.Fatal(err)
		}
		f.ok(f.task, "init", "--builder-pool")
		if after, err := os.Stat(lock); err != nil || !os.SameFile(info, after) ||
			readFile(t, path) != bound || !strings.Contains(f.ok(f.task, "logs", id).stdout, "queued on v1") {
			t.Fatal("promotion lost the primary identity, checkout lock or history")
		}
		assertStateVersion(t, f, 2)
	})
	t.Run("interrupted restore", func(t *testing.T) {
		f := newFixture(t)
		current := f.xq
		f.xq = old
		f.initQueue(f.repo)
		commit := f.commit(f.task, "README.md", "interrupted\n", "old task")
		f.hold("restore")
		id, _ := f.submit(f.task, nil, fixtureArgv("say=old worker"))
		f.reached("restore")
		f.ok(f.task, "pause")
		if pid := f.workerPID(); pid <= 0 {
			t.Fatal("worker PID missing")
		} else if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		f.waitWorkerExit()
		f.unhold("restore")
		f.xq = current
		path := filepath.Join(f.stateDir, "registration.json")
		before := readFile(t, path)
		state := readFile(t, filepath.Join(f.stateDir, "state.json"))
		f.ok(f.task, "init")
		f.refuse(f.task, "init", "--builder-pool")
		if r := f.refuse(f.task, "recover"); !strings.Contains(r.stderr, "no registered worktree identity") {
			t.Fatal(r)
		}
		if f.status().ReadyToEdit || f.jobRef(id) != commit || f.git(f.builder, "rev-parse", "HEAD") != commit ||
			readFile(t, path) != before || readFile(t, filepath.Join(f.stateDir, "state.json")) != state {
			t.Fatal("an interrupted unbound registration was adopted or its evidence changed")
		}
	})
}
