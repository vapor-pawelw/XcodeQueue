package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestSingleBuilderRejectsExchangeDuringLFSInspection(t *testing.T) {
	t.Run("materialize", func(t *testing.T) { exchangeDuringLFSInspection(t, false) })
	t.Run("restore", func(t *testing.T) { exchangeDuringLFSInspection(t, true) })
}

func exchangeDuringLFSInspection(t *testing.T, restoring bool) {
	f, payload, pointer := snapshotLFSFixture(t)
	base := f.git(f.builder, "rev-parse", "HEAD")
	reached, release := f.path("inspecting-lfs"), f.releasePath("inspecting-lfs")
	armed := f.path("armed")
	// Hold asset discovery after the runner has checked the staged builder
	// but before LFS opens the directory it will write through.
	script := fmt.Sprintf(`#!/bin/sh
set -eu
if [ -e '%s' ] && [ "$#" -ge 5 ] && [ "$1" = '--git-dir=%s' ] &&
   [ "$3" = rev-parse ] && [ "$5" = --git-common-dir ]; then
    touch '%s'
    while [ ! -e '%s' ]; do sleep 0.02; done
fi
exec /usr/bin/git "$@"
`, armed, filepath.Join(f.builder, ".git"), reached, release)
	if err := os.WriteFile(filepath.Join(f.bin, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	ran := f.path("launched")
	if restoring {
		f.hold("restore")
	} else {
		writeFile(t, armed, "")
	}
	id, _ := f.submit(f.task, []string{"--snapshot"}, fixtureArgv("touch="+ran))
	if restoring {
		f.reached("restore")
		writeFile(t, armed, "")
		f.unhold("restore")
	}
	f.awaitFile(reached)
	staged := f.job(id).Commit
	other := filepath.Join(f.root, "other-slot")
	saved := filepath.Join(f.root, "saved")
	f.git(f.repo, "worktree", "add", "--detach", other, staged)
	want := pointer
	if restoring {
		want = payload
		writeFile(t, filepath.Join(other, "app", "asset.bin"), payload)
	}
	f.git(f.repo, "worktree", "move", f.builder, saved)
	f.git(f.repo, "worktree", "move", other, f.builder)
	f.release(release)
	f.waitDone(id)
	assertStateVersion(t, f, 3)
	if exists(ran) != restoring || f.jobRef(id) != staged || f.status().Builder.Health != "blocked" {
		t.Fatal("unexpected snapshot launch or missing recovery evidence")
	}
	for _, root := range []string{f.builder, saved} {
		if got := readFile(t, filepath.Join(root, "app", "asset.bin")); got != want {
			t.Fatalf("changed LFS content in %q after the worktree exchange: %q", root, got)
		}
	}
	f.git(f.repo, "worktree", "move", f.builder, other)
	f.git(f.repo, "worktree", "move", saved, f.builder)
	f.ok(f.task, "recover")
	if f.git(f.builder, "rev-parse", "HEAD") != base || readFile(t, filepath.Join(other, "app", "asset.bin")) != want {
		t.Fatal("snapshot recovery did not restore only the registered builder")
	}
	f.waitRefReleased(id)
}

// A different linked worktree can have the same repository, HEAD, mode and
// valid Git backlink as the builder. None of those authorize restoration.
func TestSingleBuilderRejectsExchangedWorktree(t *testing.T) {
	for _, cp := range []string{"staged", "launch", "restore", "restart", "recover"} {
		t.Run(cp, func(t *testing.T) {
			f := newFixture(t)
			f.initQueue(f.repo)
			base := f.git(f.builder, "rev-parse", "HEAD")
			staged := f.commit(f.task, "README.md", "task content\n", "pin a different commit")
			saved := filepath.Join(f.root, "original-builder")
			other := filepath.Join(f.root, "other-worktree")
			f.git(f.repo, "worktree", "add", "--detach", other, staged)
			hold := cp
			interrupted := cp == "restart" || cp == "recover"
			if interrupted {
				hold = "restore"
			}
			f.hold(hold)
			ran := f.path("launched")
			id, _ := f.submit(f.task, nil, fixtureArgv("touch="+ran, "say=build"))
			f.reached(hold)
			if f.git(f.builder, "rev-parse", "HEAD") != staged {
				t.Fatal("builder did not stage the task commit")
			}
			f.git(f.repo, "worktree", "move", f.builder, saved)
			f.git(f.repo, "worktree", "move", other, f.builder)
			f.ok(f.task, "pause")
			if cp == "restore" {
				f.refuse(f.task, "recover") // Even while a live worker owns the lease.
			}
			if interrupted {
				if pid := f.workerPID(); pid <= 0 {
					t.Fatal("worker PID missing")
				} else if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
					t.Fatal(err)
				}
				f.waitWorkerExit()
			}
			f.unhold(hold)
			switch cp {
			case "restart":
				f.ok(f.task, "resume") // A new worker must reconcile the dead owner's journal.
			case "recover":
				f.refuse(f.task, "recover") // Reconcile directly, with dispatch still paused.
			}
			f.waitDone(id)
			if cp == "restart" {
				f.ok(f.task, "pause")
			}
			f.waitWorkerExit()
			if exists(ran) != (hold == "restore") {
				t.Fatalf("unexpected command launch at %s", cp)
			}
			status := f.status()
			if status.ReadyToEdit || status.Builder.Health != "blocked" || status.Builder.BlockReason == nil ||
				!strings.Contains(status.Builder.BlockReason.Message, "worktree identity changed") {
				t.Fatalf("replacement was advertised as safe: %+v", status)
			}
			f.refuse(f.repo, "doctor", "--json")
			if cp == "restore" && !strings.Contains(f.ok(f.repo, "logs", id).stdout, "build") {
				t.Fatal("blocked checkout hid the job log")
			}
			f.refuse(f.repo, "recover")
			f.refuse(f.repo, "init")
			f.refuse(f.repo, "init", "--builder-pool")
			if f.jobRef(id) != staged || f.git(f.builder, "rev-parse", "HEAD") != staged || f.git(saved, "rev-parse", "HEAD") != staged {
				t.Fatal("unsafe recovery changed a checkout or released the job pin")
			}
			f.git(f.repo, "worktree", "move", f.builder, other)
			f.git(f.repo, "worktree", "move", saved, f.builder)
			f.ok(f.repo, "recover")
			f.waitRefReleased(id)
			if !f.status().ReadyToEdit || f.git(f.builder, "rev-parse", "HEAD") != base || f.git(other, "rev-parse", "HEAD") != staged {
				t.Fatal("recovery did not restore just the registered worktree")
			}
		})
	}
}

func TestSingleBuilderRechecksAfterClaim(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.repo)
	base := f.git(f.builder, "rev-parse", "HEAD")
	target := f.commit(f.task, "app/VERSION", "task version\n", "pending task")
	other, saved := filepath.Join(f.root, "replacement"), filepath.Join(f.root, "original")
	f.git(f.repo, "worktree", "add", "--detach", other, base)
	f.hold("claimed")
	ran := f.path("launched")
	id, _ := f.submit(f.task, nil, fixtureArgv("touch="+ran))
	f.reached("claimed")
	f.git(f.repo, "worktree", "move", f.builder, saved)
	f.git(f.repo, "worktree", "move", other, f.builder)
	f.ok(f.repo, "pause") // Suppress retries after preflight.
	f.unhold("claimed")
	f.waitWorkerExit()
	if job := f.job(id); job.Phase != "queued" || job.ClaimedAt != nil || exists(ran) || f.jobRef(id) != target ||
		f.git(f.builder, "rev-parse", "HEAD") != base || f.git(saved, "rev-parse", "HEAD") != base {
		t.Fatalf("preflight staged or lost the queued job: %+v", job)
	}
	f.refuse(f.task, "recover")
	f.git(f.repo, "worktree", "move", f.builder, other)
	f.git(f.repo, "worktree", "move", saved, f.builder)
	f.ok(f.repo, "recover")
	f.ok(f.repo, "resume")
	if job, _ := f.waitDone(id); job.Outcome != "succeeded" || !exists(ran) {
		t.Fatalf("restored checkout did not run queued job: %+v", job)
	}
	f.waitRefReleased(id)
}

func TestSingleBuilderRejectsIdleReplacement(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.repo)
	f.ok(f.repo, "pause")
	base := f.git(f.builder, "rev-parse", "HEAD")
	pending, _ := f.submit(f.task, nil, fixtureArgv("say=pending"))
	f.waitWorkerExit()
	f.git(f.repo, "worktree", "move", f.builder, filepath.Join(f.root, "saved"))
	f.git(f.repo, "worktree", "add", "--detach", f.builder, base)
	for _, cmd := range [][]string{{"recover"}, {"init"}, {"init", "--builder-pool"}, {"clean", "--apply"}, {"run", "--", "/usr/bin/true"}} {
		f.refuse(f.repo, cmd...)
	}
	if q := f.status(); q.ReadyToEdit || q.Builder.Health != "blocked" {
		t.Fatalf("idle replacement was advertised as safe: %+v", q)
	}
	f.ok(f.repo, "cancel", pending)
	f.waitRefReleased(pending)
	if exists(f.builder + "-2") {
		t.Fatal("pool setup adopted the replacement")
	}
}

func TestSingleBuilderRejectsMainRootReplacement(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.task, "--use-main-worktree")
	base := f.git(f.repo, "rev-parse", "HEAD")
	staged := f.commit(f.task, "README.md", "task content\n", "stage in main")
	f.hold("restore")
	id, _ := f.submit(f.task, nil, fixtureArgv("say=build"))
	f.reached("restore")
	saved := filepath.Join(f.root, "saved")
	// Keep the original .git directory at the same path but exchange the
	// worktree root and populate it with the same staged files.
	rename := func(from, to string) {
		t.Helper()
		if err := os.Rename(from, to); err != nil {
			t.Fatal(err)
		}
	}
	rename(f.repo, saved)
	if err := os.Mkdir(f.repo, 0o700); err != nil {
		t.Fatal(err)
	}
	rename(filepath.Join(saved, ".git"), filepath.Join(f.repo, ".git"))
	f.git(f.repo, "checkout-index", "-a")
	f.unhold("restore")
	f.waitDone(id)
	f.ok(f.task, "pause")
	f.refuse(f.task, "recover")
	f.refuse(f.task, "init", "--use-main-worktree")
	if f.status().ReadyToEdit || f.jobRef(id) != staged || f.git(f.repo, "rev-parse", "HEAD") != staged {
		t.Fatal("replacement main worktree was accepted")
	}
	rename(filepath.Join(f.repo, ".git"), filepath.Join(saved, ".git"))
	rename(f.repo, filepath.Join(f.root, "replacement"))
	rename(saved, f.repo)
	f.ok(f.task, "recover")
	f.waitRefReleased(id)
	if got := f.checkoutState(f.repo); got.Head != base || got.Branch != "refs/heads/main" || got.Status != "" {
		t.Fatalf("main checkout was not restored: %+v", got)
	}
}

func TestSingleBuilderHoldsOrphanGitLock(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.repo)
	base := f.git(f.builder, "rev-parse", "HEAD")
	f.ok(f.repo, "pause")
	entered, release, completed := f.holdGitFilter(f.builder)
	id, _ := f.submit(f.repo, nil, fixtureArgv("say=never"))
	next, early := f.submitExclusiveAfterFilter(completed)
	f.ok(f.repo, "resume")
	f.awaitFile(entered)
	if pid := f.workerPID(); pid <= 0 {
		t.Fatal("worker PID missing")
	} else if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	f.waitWorkerExit()
	if !f.checkoutLockHeld("slot-1") {
		t.Fatal("surviving Git lost the single builder's mutation lock")
	}

	f.ok(f.repo, "resume")
	job, _ := f.waitDone(id)
	f.ok(f.repo, "pause")
	status := f.status()
	if job.Outcome != "failed" || job.StartedAt != nil || status.ReadyToEdit || status.Builder.BlockReason == nil ||
		status.Builder.BlockReason.Code != "checkout_activity_unverified" || f.job(next).Phase != "queued" || f.jobRef(id) != job.Commit {
		t.Fatalf("interrupted Git did not retain the checkout and pin: %+v", status)
	}
	f.refuse(f.repo, "recover")
	f.release(release)
	f.awaitFile(completed)
	f.eventually("orphaned Git exit", func() (bool, string) {
		return !f.checkoutLockHeld("slot-1"), "held"
	})
	if exists(early) {
		t.Fatal("another build overlapped the surviving Git process")
	}
	if result := f.run(f.task, "recover"); result.code == 0 {
		f.waitRefReleased(id)
		if f.git(f.builder, "rev-parse", "HEAD") != base || !f.status().ReadyToEdit {
			t.Fatal("recovery did not verify the original checkout")
		}
	} else if f.status().Builder.Health != "blocked" || f.jobRef(id) != job.Commit {
		// If Git left a partially switched checkout, keep it for inspection.
		t.Fatalf("recovery lost evidence of an incomplete checkout: %s", result)
	}
	f.ok(f.repo, "cancel", next)
}

func TestSingleBuilderCancellationCannotClearBusyLock(t *testing.T) {
	f, id := cancelSingleBuilderWithBusyLock(t)
	f.ok(f.task, "recover")
	f.waitRefReleased(id)
	if !f.status().ReadyToEdit {
		t.Fatal("idle checkout not verified after the lock was released")
	}
}

func cancelSingleBuilderWithBusyLock(t *testing.T) (*fixture, string) {
	t.Helper()
	f := newFixture(t)
	f.initQueue(f.repo)
	f.hold("claimed")
	id, _ := f.submit(f.task, nil, fixtureArgv("say=never"))
	f.reached("claimed")
	lock, err := os.Open(filepath.Join(f.stateDir, "slot-1.checkout.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	f.ok(f.repo, "pause", "--abort")
	job, _ := f.waitDone(id)
	if q := f.status(); q.ReadyToEdit || q.Builder.BlockReason == nil || q.Builder.BlockReason.Code != "checkout_activity_unverified" ||
		job.Outcome != "cancelled" || job.StartedAt != nil || f.jobRef(id) != job.Commit {
		t.Fatalf("cancellation lost lock uncertainty: %+v", q)
	}
	f.refuse(f.task, "recover")
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	return f, id
}
