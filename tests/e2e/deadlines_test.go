package e2e

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Exercise the detached worker with no other activation between admission and
// the deadline. The blocked job and the untimed successor both need their pins.
func TestBlockedBuilderWaitDeadline(t *testing.T) {
	t.Run("single", func(t *testing.T) { checkBlockedDeadline(t, false) })
	t.Run("pool", func(t *testing.T) { checkBlockedDeadline(t, true) })
}

func checkBlockedDeadline(t *testing.T, pool bool) {
	f := newFixture(t)
	if pool {
		f.initPool()
	} else {
		f.initQueue(f.repo)
	}
	blocked := func() bool {
		if pool {
			s := f.poolStatus()
			b := s.Builders[0].BlockReason
			return s.DispatchHeld && b != nil && b.Code == "restore_failed"
		}
		b := f.status().Builder
		return b.Health == "blocked" && b.BlockReason != nil && b.BlockReason.Code == "restore_failed"
	}
	dirty, _ := f.submit(f.task, nil, fixtureArgv("edit=README.md"))
	f.waitDone(dirty)
	f.waitWorkerExit()
	if !blocked() {
		t.Fatal("expected an exclusive checkout block")
	}
	builder := f.checkoutState(f.builder)
	ran, expiredRan := f.path("next"), f.path("expired")
	next, _ := f.submit(f.task, nil, fixtureArgv("touch="+ran))
	short, _ := f.submit(f.task, []string{"--wait-timeout=750ms"}, fixtureArgv("touch="+expiredRan))
	wait := f.run(f.task, "wait", short, "--timeout=5s")
	job := f.job(short)
	if wait.code != 1 || job.Outcome != "timed_out" || job.Diagnostic == nil || job.Diagnostic.Code != "wait_timeout" ||
		job.ClaimedAt != nil || job.StartedAt != nil || job.FinishedAt == nil || job.FinishedAt.Sub(job.AdmittedAt) < 750*time.Millisecond {
		t.Fatalf("deadline while blocked: %+v\n%s", job, wait)
	}
	f.waitRefReleased(short)
	f.waitWorkerExit()
	if f.jobRef(dirty) != f.job(dirty).Commit || f.jobRef(next) != f.job(next).Commit ||
		f.job(next).ClaimedAt != nil || !blocked() ||
		f.checkoutState(f.builder) != builder || exists(ran) || exists(expiredRan) {
		t.Fatal("expiry changed the blocked checkout, lost pins or dispatched work")
	}

	f.ok(f.task, "pause")
	later, _ := f.submit(f.task, []string{"--wait-timeout=1m"}, fixtureArgv("say=later"))
	t.Cleanup(func() { f.run(f.task, "cancel", later) })
	if refused := f.refuse(f.task, "recover"); !strings.Contains(refused.stderr, "could not be safely restored") {
		t.Fatalf("recovery never inspected the dirty checkout: %s", refused)
	}
	if f.checkoutState(f.builder) != builder || f.jobRef(dirty) == "" {
		t.Fatal("refused recovery modified the blocked checkout or released its pin")
	}
	f.git(f.builder, "restore", "--", "README.md")
	f.ok(f.task, "recover")
	f.waitRefReleased(dirty)
	if (pool && !f.poolStatus().ReadyToEdit) || (!pool && !f.status().ReadyToEdit) ||
		f.job(later).ClaimedAt != nil || f.jobRef(later) == "" || exists(ran) {
		t.Fatal("recovery lost pause or the waiting job")
	}
	f.ok(f.task, "resume")
	for _, id := range []string{next, later} {
		if result, _ := f.waitDone(id); result.Outcome != "succeeded" {
			t.Fatalf("successor failed after recovery: %+v", result)
		}
	}
	if !exists(ran) || exists(expiredRan) {
		t.Fatal("unexpected dispatch after recovery")
	}
}

// On SIGTERM the pool stops claiming jobs but must keep servicing deadlines
// while it drains its running slots and waits for restoration to finish.
func TestBuilderPoolDeadlineDuringShutdown(t *testing.T) {
	f := newFixture(t)
	f.initPool()
	f.hold("restore")
	started := f.path("started")
	active, _ := f.submit(f.task, []string{"--isolated"},
		fixtureArgv("onsignal="+f.path("stopped"), "touch="+started, "await="+f.releasePath("active")))
	f.awaitFile(started)
	f.ok(f.task, "pause")
	pid := f.workerPID()
	if pid <= 0 {
		t.Fatal("fixture worker PID missing")
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if id := f.reached("restore"); id != f.storedJobID(active) {
		t.Fatalf("unexpected job restoring: %s", id)
	}
	due, _ := f.submit(f.repo, []string{"--wait-timeout=500ms"}, fixtureArgv("say=never"))
	if wait := f.run(f.task, "wait", due, "--timeout=5s"); wait.code != 1 || f.job(due).Outcome != "timed_out" {
		t.Fatalf("waiting deadline stalled while draining: %s", wait)
	}
	f.waitRefReleased(due)
	if f.job(due).ClaimedAt != nil || f.job(active).Phase != "restoring" || f.jobRef(active) == "" {
		t.Fatal("expiry changed the active lease or launched a job")
	}
	next, _ := f.submit(f.repo, nil, fixtureArgv("say=after shutdown"))
	f.ok(f.task, "resume") // The stopping worker still owns the queue.
	f.unhold("restore")
	if wait := f.run(f.task, "wait", next, "--timeout=8s"); wait.code != 0 {
		t.Fatalf("resume was lost during shutdown: %s", wait)
	}
	f.ok(f.task, "pause")
	f.waitWorkerExit()
	if job := f.job(active); job.Outcome != "cancelled" || !f.poolStatus().ReadyToEdit {
		t.Fatalf("shutdown left the pool unsafe: %+v", job)
	}
}

// The setup process owns worker.lock while Git is creating slot 2. A new
// submission sees the lock held and depends on that owner to handle its timer.
func TestDeadlineDuringPoolSetup(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.repo)
	f.ok(f.repo, "pause")
	entered, release, _ := f.holdGitFilter(f.builder + "-2")
	ctx, cancel := context.WithTimeout(t.Context(), commandTimeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	setup, err := f.startXQ(ctx, f.repo, &stdout, &stderr, "init", "--builder-pool")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if setup.ProcessState == nil {
			f.release(release)
			_ = setup.Wait()
		}
	}()
	f.awaitFile(entered)
	ran := f.path("ran")
	pending, _ := f.submit(f.repo, nil, fixtureArgv("touch="+ran))
	due, _ := f.submit(f.repo, []string{"--wait-timeout=500ms"}, fixtureArgv("say=never"))
	f.refuse(f.repo, "recover")
	f.ok(f.repo, "resume")
	if wait := f.run(f.task, "wait", due, "--timeout=5s"); wait.code != 1 || f.job(due).Outcome != "timed_out" {
		t.Fatalf("waiting deadline stalled behind setup: %s", wait)
	}
	f.waitRefReleased(due)
	if f.job(due).ClaimedAt != nil || f.job(pending).ClaimedAt != nil || f.jobRef(pending) == "" || exists(ran) {
		t.Fatal("resuming during setup bypassed the maintenance lease")
	}
	f.release(release)
	if err := setup.Wait(); err != nil {
		t.Fatalf("pool setup: %v\n%s\n%s", err, stdout.String(), stderr.String())
	}
	if result, _ := f.waitDone(pending); result.Outcome != "succeeded" || !exists(ran) || f.poolStatus().Paused {
		t.Fatalf("resume was lost during pool setup: %+v", result)
	}
}

func TestPausedDeadlineAcrossQueueUpgrades(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.repo)
	f.ok(f.task, "pause")
	ran := f.path("ran")
	pending, _ := f.submit(f.task, []string{"--wait-timeout=1m"}, fixtureArgv("touch="+ran))
	t.Cleanup(func() { f.run(f.task, "cancel", pending) })
	f.ok(f.task, "init", "--builder-pool")
	assertStateVersion(t, f, 2)
	writeFile(t, filepath.Join(f.task, "app", "VERSION"), "snapshot\n")
	snap, _ := f.submit(f.task, []string{"--snapshot", "--wait-timeout=500ms"}, fixtureArgv("say=never"))
	assertStateVersion(t, f, 3)
	if result, _ := f.waitDone(snap); result.Outcome != "timed_out" || result.ClaimedAt != nil {
		t.Fatalf("snapshot did not expire after handoff: %+v", result)
	}
	f.waitRefReleased(snap)
	if !f.poolStatus().ReadyToEdit || exists(ran) || f.job(pending).ClaimedAt != nil || f.jobRef(pending) == "" {
		t.Fatal("upgrade lost the pending job or pause")
	}
	f.ok(f.task, "resume")
	if result, _ := f.waitDone(pending); result.Outcome != "succeeded" || !exists(ran) {
		t.Fatalf("pending job after resume: %+v", result)
	}
	f.waitRefReleased(pending)
}

func (f *fixture) killDeadlineWorker() {
	f.t.Helper()
	pid := f.workerPID()
	if pid <= 1 || !alive(pid) {
		f.t.Fatal("fixture deadline worker missing")
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		f.t.Fatal(err)
	}
	f.waitWorkerExit()
}

// A paused worker can die with no active lease. Even if one pool checkout
// fails verification, recovery must rearm the timer without touching the edit.
func TestPausedDeadlineAfterWorkerDeathWithDirtyPoolSlot(t *testing.T) {
	f := newFixture(t)
	f.initPool()
	f.ok(f.repo, "pause")
	ran := f.path("ran")
	due, _ := f.submit(f.task, []string{"--wait-timeout=3s"}, fixtureArgv("touch="+ran))
	f.killDeadlineWorker()
	edit := filepath.Join(f.builder+"-2", "README.md")
	writeFile(t, edit, "user edits\n")
	if refused := f.refuse(f.repo, "recover"); !strings.Contains(refused.stderr, "slot-2") {
		t.Fatalf("recovery did not report the dirty slot: %s", refused)
	}
	if wait := f.run(f.task, "wait", due, "--timeout=6s"); wait.code != 1 {
		t.Fatalf("timer stalled after recovery refusal: %s", wait)
	}
	f.waitRefReleased(due)
	f.waitWorkerExit()
	if j := f.job(due); j.Outcome != "timed_out" || j.ClaimedAt != nil ||
		!f.poolStatus().Paused || readFile(t, edit) != "user edits\n" || exists(ran) {
		t.Fatalf("invalid expiry with dirty pool slot: %+v", j)
	}
}

func TestUnpausedDeadlineAfterFailedStartupWithDirtyPoolSlot(t *testing.T) {
	f := newFixture(t)
	f.initPool()
	due, ran := overdueJobWithoutWorker(t, f)
	edit := filepath.Join(f.builder+"-2", "README.md")
	writeFile(t, edit, "user edits\n")
	if j := f.job(due); j.Phase != "queued" || f.jobRef(due) == "" || time.Since(j.AdmittedAt) < time.Millisecond {
		t.Fatalf("expected an overdue pinned admission: %+v", j)
	}
	if refused := f.refuse(f.repo, "recover"); !strings.Contains(refused.stderr, "slot-2") {
		t.Fatalf("recovery did not report the dirty slot: %s", refused)
	}
	if wait := f.run(f.task, "wait", due, "--timeout=5s"); wait.code != 1 {
		t.Fatalf("timer stalled after recovery refusal: %s", wait)
	}
	f.waitRefReleased(due)
	if j := f.job(due); j.Outcome != "timed_out" || j.ClaimedAt != nil ||
		f.poolStatus().Paused || readFile(t, edit) != "user edits\n" || exists(ran) {
		t.Fatalf("invalid expiry with dirty pool slot: %+v", j)
	}
}

// The first recovery read sees an empty, paused queue. The deadline arrives
// during Git verification, and its acknowledged worker dies before that ends.
func TestPausedDeadlineAdmittedDuringRecovery(t *testing.T) {
	for _, tt := range []struct {
		name                     string
		pool, dirty, failRestart bool
	}{
		{name: "single"},
		{name: "pool", pool: true},
		{name: "dirty pool", pool: true, dirty: true},
		{name: "restart failure", failRestart: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			if tt.pool {
				f.initPool()
			} else {
				f.initQueue(f.repo)
			}
			f.ok(f.repo, "pause")
			entered, release, env := gatePrimaryVerification(t, f, "")
			ctx, cancel := context.WithTimeout(t.Context(), commandTimeout)
			defer cancel()
			recoverCmd := f.command(ctx, f.repo, env, f.xq, "recover")
			var output bytes.Buffer
			recoverCmd.Stdout, recoverCmd.Stderr = &output, &output
			if err := recoverCmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if recoverCmd.ProcessState == nil {
					f.release(release)
					_ = recoverCmd.Wait()
				}
			}()
			f.awaitFile(entered)
			due, _ := f.submit(f.task, []string{"--wait-timeout=2s"}, fixtureArgv("say=never"))
			f.killDeadlineWorker()
			if j := f.job(due); j.Phase != "queued" || f.jobRef(due) == "" {
				t.Fatalf("expected a pending deadline: %+v", j)
			}
			if tt.dirty {
				writeFile(t, filepath.Join(f.builder+"-2", "README.md"), "user edits\n")
			}
			if tt.failRestart {
				log := filepath.Join(f.stateDir, "worker.log")
				if err := os.Rename(log, log+".old"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(log, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			f.release(release)
			err := recoverCmd.Wait()
			if tt.failRestart {
				if err == nil || !strings.Contains(output.String(), "activation failed") || f.jobRef(due) == "" || !f.status().Paused {
					t.Fatalf("missed timer restart failure: %v\n%s", err, output.String())
				}
				return
			}
			if tt.dirty {
				if err == nil || !strings.Contains(output.String(), "slot-2") {
					t.Fatalf("missed dirty checkout: %v\n%s", err, output.String())
				}
			} else if err != nil {
				t.Fatalf("recover: %v\n%s", err, output.String())
			}
			if wait := f.run(f.task, "wait", due, "--timeout=5s"); wait.code != 1 {
				t.Fatalf("late admission stranded: %s", wait)
			}
			f.waitRefReleased(due)
			if j := f.job(due); j.Outcome != "timed_out" || j.ClaimedAt != nil ||
				(tt.pool && !f.poolStatus().Paused) || (!tt.pool && !f.status().Paused) {
				t.Fatalf("recovery lost pause or missed the timer: %+v", j)
			}
		})
	}
}

func overdueJobWithoutWorker(t *testing.T, f *fixture) (due, ran string) {
	t.Helper()
	log := filepath.Join(f.stateDir, "worker.log")
	if err := os.Mkdir(log, 0o700); err != nil {
		t.Fatal(err)
	}
	ran = f.path("ran")
	failed := f.refuse(f.task, "run", "--wait-timeout=1ms", "--", fixtureBinary, "touch="+ran)
	if !strings.Contains(failed.stderr, "activation failed") {
		t.Fatal(failed)
	}
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	due = strings.TrimSpace(failed.stdout)
	return due, ran
}

func TestSingleDeadlineAfterFailedStartupWithBusyCheckout(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.repo)
	due, ran := overdueJobWithoutWorker(t, f)
	release := f.holdCheckoutInGit("slot-1")
	defer release()
	if refused := f.refuse(f.repo, "recover"); !strings.Contains(refused.stderr, "checkout lock") {
		t.Fatalf("recovery did not report the busy checkout: %s", refused)
	}
	if wait := f.run(f.task, "wait", due, "--timeout=5s"); wait.code != 1 {
		t.Fatalf("missed deadline after recovery refusal: %s", wait)
	}
	f.waitRefReleased(due)
	if j := f.job(due); j.Outcome != "timed_out" || j.ClaimedAt != nil || exists(ran) {
		t.Fatalf("invalid expiry with busy checkout: %+v", j)
	}
}

// A guarded promotion verifies the primary checkout after taking the pause
// lease and before it begins creating the second builder.
func TestDeadlineDuringPrimaryPoolVerification(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.repo)
	f.ok(f.repo, "pause")
	entered, release, env := gatePrimaryVerification(t, f, filepath.Join(f.stateDir, "pool-pause.lock"))
	_, finish := f.startConditionalInit(ifPaused, env...)
	defer f.release(release)
	f.awaitFile(entered)
	if r := f.refuse(f.repo, "resume"); !strings.Contains(r.stderr, "stay paused") {
		t.Fatal("pool setup was not reserved", r)
	}
	due, _ := f.submit(f.task, []string{"--wait-timeout=500ms"}, fixtureArgv("say=never"))
	if wait := f.run(f.task, "wait", due, "--timeout=5s"); wait.code != 1 {
		t.Fatalf("waiting deadline stalled behind primary verification: %s", wait)
	}
	f.waitRefReleased(due)
	if j := f.job(due); j.Outcome != "timed_out" || j.ClaimedAt != nil {
		t.Fatalf("invalid expiry during pool verification: %+v", j)
	}
	f.release(release)
	if result := finish(); result.code != 0 || !f.poolStatus().Paused {
		t.Fatalf("pool setup: %s", result)
	}
}

func gatePrimaryVerification(t *testing.T, f *fixture, after string) (string, string, []string) {
	t.Helper()
	entered, release := f.path("verifying"), f.releasePath("verify")
	const shim = `#!/bin/sh
if [ "$PWD" = "$GATED_BUILDER" ] && { [ -z "$AFTER" ] || [ -f "$AFTER" ]; }; then
    case " $* " in
    *" rev-parse --absolute-git-dir "*)
        : > "$ENTERED"
        while [ ! -f "$RELEASE" ]; do /bin/sleep .02; done
        ;;
    esac
fi
exec /usr/bin/git "$@"
`
	if err := os.WriteFile(filepath.Join(f.bin, "git"), []byte(shim), 0o700); err != nil {
		t.Fatal(err)
	}
	return entered, release, []string{"GATED_BUILDER=" + f.builder, "ENTERED=" + entered, "RELEASE=" + release, "AFTER=" + after}
}
