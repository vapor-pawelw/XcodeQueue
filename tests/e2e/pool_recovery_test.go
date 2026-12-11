package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"xcodequeue/internal/model"
)

func TestBuilderPoolRejectsExchangedWorktree(t *testing.T) {
	f := newFixture(t)
	f.initPool()
	original := f.builder
	base := f.git(original, "rev-parse", "HEAD")
	staged := f.commit(f.task, "README.md", "task content\n", "pin a different commit")
	savedOriginal := filepath.Join(f.root, "original-builder")
	other := filepath.Join(f.root, "other-worktree")
	f.git(f.repo, "worktree", "add", "--detach", other, staged)

	release := f.releasePath("active")
	started := f.path("active")
	ref, _ := f.submit(f.task, nil, fixtureArgv("touch="+started, "await="+release))
	f.awaitFile(started)
	f.git(f.repo, "worktree", "move", original, savedOriginal)
	f.git(f.repo, "worktree", "move", other, original)
	f.release(release)
	f.waitDone(ref)
	f.waitWorkerExit()
	if status := f.poolStatus(); !status.DispatchHeld || status.Builders[0].BlockReason == nil ||
		!strings.Contains(status.Builders[0].BlockReason.Message, "worktree identity changed") {
		t.Fatalf("the replaced worktree was not quarantined: %+v", status)
	}

	f.refuse(f.repo, "recover")
	for _, dir := range []string{original, savedOriginal} {
		if got := f.git(dir, "rev-parse", "HEAD"); got != staged {
			t.Fatalf("recovery changed %s to %s", dir, got)
		}
	}
	f.git(f.repo, "worktree", "move", original, other)
	f.git(f.repo, "worktree", "move", savedOriginal, original)
	f.ok(f.repo, "pause")
	f.ok(f.repo, "recover")
	if f.git(original, "rev-parse", "HEAD") != base || f.git(other, "rev-parse", "HEAD") != staged {
		t.Fatal("recovery did not restore just the registered worktree")
	}

	// Physical identity must also be checked when all durable slots look idle.
	f.git(f.repo, "worktree", "move", original, savedOriginal)
	f.git(f.repo, "worktree", "move", other, original)
	f.refuse(f.repo, "clean", "--apply", "--json")
	if status := f.poolStatus(); status.ReadyToEdit || status.Builder.Health != model.BuilderDegraded {
		t.Fatalf("idle replacement was advertised as safe: %+v", status)
	}
}

func (f *fixture) holdGitFilter(path string) (entered, release, completed string) {
	f.t.Helper()
	entered, release, completed = f.path("smudge.pid"), f.releasePath("smudge"), f.path("smudge.done")
	filter := f.path("filter.sh")
	script := fmt.Sprintf(`#!/bin/sh
if [ "$PWD" = "%s" ]; then
  printf '%%s\n' "$$" > "%s"
  while [ ! -f "%s" ]; do /bin/sleep .05; done
  /usr/bin/touch "%s"
fi
exec /bin/cat
`, path, entered, release, completed)
	writeFile(f.t, filter, script)
	if err := os.Chmod(filter, 0o700); err != nil {
		f.t.Fatal(err)
	}
	f.git(f.repo, "config", "filter.xq-test.smudge", filter)
	writeFile(f.t, filepath.Join(f.repo, ".gitattributes"), "filtered filter=xq-test\n")
	f.git(f.repo, "add", "--", ".gitattributes")
	f.commit(f.repo, "filtered", "payload\n", "exercise Git smudge")
	return
}

func (f *fixture) checkoutLockHeld(slot string) bool {
	f.t.Helper()
	lock, err := os.Open(filepath.Join(f.stateDir, slot+".checkout.lock"))
	if err != nil {
		f.t.Fatal(err)
	}
	defer lock.Close()
	switch err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); {
	case errors.Is(err, syscall.EWOULDBLOCK):
		return true
	case err != nil:
		f.t.Fatal(err)
	}
	return false
}

func (f *fixture) submitExclusiveAfterFilter(completed string) (string, string) {
	f.t.Helper()
	early := f.path("ordinary-overlapped")
	cmd := fmt.Sprintf("test -f %q || /usr/bin/touch %q", completed, early)
	ref, _ := f.submit(f.repo, nil, []string{"/bin/sh", "-c", cmd})
	return ref, early
}

func TestBuilderPoolHoldsDispatchForOrphanGit(t *testing.T) {
	f := newFixture(t)
	f.initPool()
	f.ok(f.repo, "pause")
	entered, release, completed := f.holdGitFilter(f.builder)
	job, _ := f.submit(f.repo, []string{"--isolated"}, fixtureArgv("say=should never launch"))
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
		t.Fatal("orphaned Git lost its inherited checkout lock")
	}

	f.ok(f.repo, "resume")
	if result, _ := f.waitDone(job); result.Outcome != "failed" {
		t.Fatalf("orphaned stage ended as %+v", result)
	}
	status := f.poolStatus()
	if !status.DispatchHeld || status.Builders[0].BlockReason == nil ||
		status.Builders[0].BlockReason.Code != "checkout_activity_unverified" || f.job(next).Phase != "queued" {
		t.Fatalf("stage activity did not hold the pool: %+v", status)
	}
	f.refuse(f.repo, "recover")
	f.release(release)
	f.awaitFile(completed)
	f.eventually("orphaned checkout lock release", func() (bool, string) {
		return !f.checkoutLockHeld("slot-1"), "held"
	})
	recovery := f.run(f.repo, "recover")
	if recovery.code != 0 {
		// The interrupted Git switch may leave a partially updated index.
		// Its files must stay in the affected slot for inspection.
		if status := f.poolStatus(); status.DispatchHeld || status.Builder.Health != model.BuilderDegraded {
			t.Fatalf("quiescent Git did not leave a path-local block: %s", recovery)
		}
	}
	if result, _ := f.waitDone(next); result.Outcome != "succeeded" || exists(early) {
		t.Fatalf("ordinary successor overlapped orphan Git: %+v", result)
	}
}

func TestBuilderPoolInterruptedSetupHoldsLegacyQueue(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.repo)
	f.ok(f.repo, "pause")
	entered, release, completed := f.holdGitFilter(f.builder + "-2")
	next, early := f.submitExclusiveAfterFilter(completed)
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	setup := f.command(ctx, f.repo, nil, f.xq, "init", "--builder-pool")
	if err := setup.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = setup.Process.Kill()
		_ = setup.Wait()
	}()
	f.awaitFile(entered)
	if err := setup.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = setup.Wait()
	f.waitWorkerExit()
	if !f.checkoutLockHeld("slot-2") {
		t.Fatal("orphaned setup Git lost its inherited checkout lock")
	}
	state := readFile(t, filepath.Join(f.stateDir, "state.json"))
	if !strings.Contains(state, `"version": 2`) || !strings.Contains(state, `"pool_setup_lock"`) {
		t.Fatalf("setup did not persist its mutation evidence: %s", state)
	}
	f.refuse(f.repo, "recover")
	f.ok(f.repo, "resume")
	var status model.QueueStatus
	out := f.ok(f.repo, "status", "--json")
	if err := json.Unmarshal([]byte(out.stdout), &status); err != nil || !status.DispatchHeld || f.job(next).Phase != "queued" {
		t.Fatalf("setup activity did not hold the queue: %+v, %v", status, err)
	}

	f.release(release)
	f.awaitFile(completed)
	if result, _ := f.waitDone(next); result.Outcome != "succeeded" || exists(early) {
		t.Fatalf("ordinary successor overlapped orphan setup Git: %+v", result)
	}
	f.ok(f.repo, "pause")
	f.ok(f.repo, "init", "--builder-pool")
	if status := f.poolStatus(); !status.ReadyToEdit {
		t.Fatalf("pool setup retry did not reuse the registered slot: %+v", status)
	}
}

func TestBuilderPoolUpgradeRefusesStoppedWorker(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.repo)
	first := f.runEnv(f.repo, []string{"XQ_TEST_IDLE_TIMEOUT=30s", "XQ_TEST_POLL_INTERVAL=250ms"},
		"run", "--", fixtureBinary, "say=existing history")
	if first.code != 0 {
		t.Fatal(first)
	}
	old := strings.TrimSpace(first.stdout)
	f.waitDone(old)
	pid := f.workerPID()
	if pid <= 0 {
		t.Fatal("single-builder worker PID missing")
	}
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	defer syscall.Kill(pid, syscall.SIGCONT)
	f.ok(f.repo, "pause")
	pending, _ := f.submit(f.repo, nil, fixtureArgv("say=pending through upgrade"))
	statePath := filepath.Join(f.stateDir, "state.json")
	before := readFile(t, statePath)
	refusal := f.refuse(f.repo, "init", "--builder-pool")
	if !strings.Contains(refusal.stderr, "queue worker still owns the queue") ||
		readFile(t, statePath) != before || exists(f.builder+"-2") {
		t.Fatalf("upgrade changed the queue while the stopped worker held ownership: %s", refusal)
	}
	if err := syscall.Kill(pid, syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	f.waitWorkerExit()
	f.ok(f.repo, "init", "--builder-pool")
	f.ok(f.repo, "resume")
	f.waitDone(pending)
	if !strings.Contains(f.ok(f.repo, "logs", old).stdout, "existing history") {
		t.Fatal("upgrade discarded existing history")
	}
}

func TestBuilderPoolExpiresWaitingWhilePausedAndDegraded(t *testing.T) {
	f := newFixture(t)
	f.initPool()
	dirty, _ := f.submit(f.task, []string{"--isolated"}, fixtureArgv("edit=README.md"))
	f.waitDone(dirty)
	f.ok(f.repo, "pause")
	if status := f.poolStatus(); status.Builder.Health != model.BuilderDegraded {
		t.Fatalf("fixture did not degrade the pool: %+v", status)
	}
	pending, _ := f.submit(f.repo, []string{"--wait-timeout=600ms"}, fixtureArgv("say=should not launch"))
	result, _ := f.waitDone(pending)
	delay := result.FinishedAt.Sub(result.AdmittedAt)
	if result.Outcome != "timed_out" || delay > 1600*time.Millisecond || !f.poolStatus().Paused {
		t.Fatalf("waiting deadline failed while paused, elapsed %s, %+v", delay, result)
	}
}
