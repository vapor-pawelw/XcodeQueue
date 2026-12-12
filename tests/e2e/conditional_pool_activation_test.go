package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// Hold writes while allowing a real CLI to read the queue snapshot.
func (f *fixture) holdQueueWrites() func() {
	f.t.Helper()
	gate, err := os.Open(filepath.Join(f.stateDir, "state.lock"))
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { gate.Close() })
	if err := syscall.Flock(int(gate.Fd()), syscall.LOCK_SH); err != nil {
		f.t.Fatal(err)
	}
	return func() {
		if err := gate.Close(); err != nil {
			f.t.Fatal(err)
		}
	}
}

func TestConditionalPoolRefusesOrphanWithoutRecovery(t *testing.T) {
	for _, variant := range []string{"alone", "queued", "timed"} {
		t.Run(variant, func(t *testing.T) {
			f := newFixture(t)
			f.initQueue(f.repo)
			original := f.checkoutState(f.builder)
			f.commit(f.task, "app/VERSION", "interrupted\n", "stage a different commit")
			f.hold("staged")
			a, _ := f.submit(f.task, nil, fixtureArgv("say=never launched"))
			if f.reached("staged") != f.storedJobID(a) {
				t.Fatal("unexpected staged job")
			}
			f.ok(f.repo, "pause")
			var b string
			if variant != "alone" {
				var options []string
				if variant == "timed" {
					options = []string{"--wait-timeout=5m"}
				}
				b, _ = f.submit(f.repo, options, fixtureArgv("say=successor"))
			}
			pid := f.workerPID()
			if pid <= 0 || !alive(pid) {
				t.Fatal("fixture worker missing")
			}
			if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			f.waitWorkerExit()
			f.unhold("staged")
			staged, refs := f.checkoutState(f.builder), f.queueRefs()
			if staged.Head == original.Head || f.jobRef(a) != staged.Head {
				t.Fatal("fixture lacks a pinned, staged orphan")
			}
			// In one fixture, remove the unused lock file after its owner
			// has died. Even a brief ownership attempt would recreate it.
			lockPath := filepath.Join(f.stateDir, "worker.lock")
			if variant == "alone" {
				if err := os.Remove(lockPath); err != nil {
					t.Fatal(err)
				}
			}

			// Race a real resume against setup. Unavailable builders must
			// refuse before attempting a write, even with resume pending.
			// Also test a timed successor with no competing client at all.
			resume := func() result { return f.run(f.repo, "resume") }
			if variant != "timed" {
				release := f.holdQueueWrites()
				_, finish := f.startPoolCommand(f.repo, nil, "resume")
				resume = func() result {
					release()
					return finish()
				}
			}
			unchanged := f.checkPoolUnchanged()
			r := f.run(f.task, "init", "--builder-pool", ifPaused)
			f.checkPoolRefusal(ifPaused, r)
			if !strings.Contains(r.stderr, "xq recover") || exists(filepath.Join(f.stateDir, "slot-2.checkout.lock")) {
				t.Fatalf("setup did not reject the unavailable builder before reservation: %s", r)
			}
			if variant == "alone" && exists(lockPath) {
				t.Fatal("refused setup attempted worker ownership")
			}
			if variant == "timed" {
				// The ordinary command also borrows worker.lock, but a
				// refusal must not dispatch recovery for the existing lease.
				f.refuse(f.task, "init", "--builder-pool")
			}
			unchanged()
			if held, err := lockHeld(f.stateDir); err != nil || held || f.queueRefs() != refs || f.checkoutState(f.builder) != staged {
				t.Fatalf("refusal triggered worker recovery: held=%v, err=%v", held, err)
			}

			// A single explicit resume must still recover the orphan, even
			// when there is no dispatchable successor to trigger activation.
			if r := resume(); r.code != 0 {
				t.Fatalf("resume: %s", r)
			}
			if job, _ := f.waitDone(a); job.Outcome != "failed" || job.Diagnostic == nil || job.Diagnostic.Code != "worker_interrupted" {
				t.Fatalf("orphan after resume: %+v", job)
			}
			if b != "" {
				if job, _ := f.waitDone(b); job.Outcome != "succeeded" {
					t.Fatalf("successor: %+v", job)
				}
			}
			f.waitRefReleased(a)
			if f.checkoutState(f.builder) != original {
				t.Fatal("resume did not restore the primary checkout")
			}
		})
	}
}

func TestConditionalPoolActivationBeforeReservation(t *testing.T) {
	for _, variant := range []string{"resume pending", "submit after empty resume"} {
		t.Run(variant, func(t *testing.T) {
			f := newFixture(t)
			f.initQueue(f.repo)
			f.ok(f.repo, "pause")
			if err := os.WriteFile(filepath.Join(f.bin, "team-build"), []byte("#!/bin/sh\necho worked\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			if variant == "resume pending" {
				f.submit(f.repo, nil, []string{"team-build"})
				f.waitWorkerExit()
			}

			// Allow both snapshot reads but hold the maintenance write.
			// Stop setup at that point so a real resume can commit first.
			release := f.holdQueueWrites()
			setup, finish := f.startConditionalInit(ifPaused, "PATH=/usr/bin:/bin:/usr/sbin:/sbin")
			f.awaitFile(filepath.Join(f.stateDir, "pool-pause.lock"))
			if err := setup.Signal(syscall.SIGSTOP); err != nil {
				t.Fatal(err)
			}
			defer setup.Signal(syscall.SIGCONT)
			f.eventually("setup process stopped", func() (bool, string) {
				out, err := exec.CommandContext(t.Context(), "/bin/ps", "-o", "stat=", "-p", strconv.Itoa(setup.Pid)).Output()
				return err == nil && strings.HasPrefix(strings.TrimSpace(string(out)), "T"), string(out)
			})
			if held, err := lockHeld(f.stateDir); err != nil || !held {
				t.Fatalf("setup lacks worker ownership: %v, %v", held, err)
			}
			release()

			// Only the winning client can find team-build. Its activation
			// may wait for setup to relinquish worker.lock after the write.
			args := []string{"resume"}
			if variant == "submit after empty resume" {
				f.ok(f.repo, "resume")
				args = []string{"run", "--", "team-build"}
			}
			_, client := f.startPoolCommand(f.repo, nil, args...)
			f.eventually("winning queue write", func() (bool, string) {
				s := f.status()
				return !s.Paused && len(s.Jobs) == 1, "resume or submission pending"
			})
			if err := setup.Signal(syscall.SIGCONT); err != nil {
				t.Fatal(err)
			}
			f.checkPoolRefusal(ifPaused, finish())
			if r := client(); r.code != 0 {
				t.Fatalf("winning client: %s", r)
			}
			if job, _ := f.waitDone("job-1"); job.Outcome != "succeeded" || exists(f.builder+"-2") {
				t.Fatalf("refused setup took over activation or created a slot: %+v", job)
			}
		})
	}
}

// A paused timer worker yields to setup, but a checkout lock prevents the
// maintenance reservation. The yielding worker must recheck after release.
func TestConditionalPoolRefusalPreservesDeadline(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.repo)
	f.ok(f.repo, "pause")
	gate, err := os.OpenFile(filepath.Join(f.stateDir, "slot-2.checkout.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Close()
	if err := syscall.Flock(int(gate.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	due, _ := f.submit(f.repo, []string{"--wait-timeout=3s"}, fixtureArgv("say=never launched"))
	if pid := f.workerPID(); pid <= 0 || !alive(pid) {
		t.Fatal("deadline worker missing")
	}
	r := f.refuse(f.task, "init", "--builder-pool", ifPaused)
	f.checkPoolRefusal(ifPaused, r)
	if !strings.Contains(r.stderr, "checkout mutation") {
		t.Fatalf("setup failed before contention: %s", r)
	}
	if wait := f.run(f.task, "wait", due, "--timeout=8s"); wait.code != 1 {
		t.Fatalf("setup stranded the deadline: %s", wait)
	}
	f.waitRefReleased(due)
	if j := f.job(due); j.Outcome != "timed_out" || j.ClaimedAt != nil || !f.status().Paused || exists(f.builder+"-2") {
		t.Fatalf("deadline after refusal: %+v", j)
	}
}
