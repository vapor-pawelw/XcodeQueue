package e2e

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

const (
	ifNew    = "--if-unregistered"
	ifPaused = "--if-paused-single"
)

func (f *fixture) checkPoolRefusal(condition string, r result) {
	f.t.Helper()
	if r.code != 1 || r.stdout != "" || !strings.Contains(r.stderr, condition) || !strings.Contains(r.stderr, "xq status") {
		f.t.Fatalf("expected actionable conditional setup refusal: %s", r)
	}
}

// Capture both records and Git's worktree list after the competing operation
// has committed. Even a short-lived maintenance reservation changes state.json.
func (f *fixture) checkPoolUnchanged() func() {
	f.t.Helper()
	state, reg := filepath.Join(f.stateDir, "state.json"), filepath.Join(f.stateDir, "registration.json")
	beforeState, beforeReg := readFile(f.t, state), readFile(f.t, reg)
	trees := f.git(f.repo, "worktree", "list", "--porcelain")
	return func() {
		f.t.Helper()
		if readFile(f.t, state) != beforeState || readFile(f.t, reg) != beforeReg ||
			f.git(f.repo, "worktree", "list", "--porcelain") != trees {
			f.t.Fatal("conditional refusal changed queue, registration or worktrees")
		}
	}
}

func TestConditionalPoolFreshAndExisting(t *testing.T) {
	f := newFixture(t)
	before := f.git(f.repo, "worktree", "list", "--porcelain")
	f.checkPoolRefusal(ifPaused, f.run(f.task, "init", "--builder-pool", ifPaused))
	if exists(filepath.Join(f.home, ".local", "state")) || f.git(f.repo, "worktree", "list", "--porcelain") != before {
		t.Fatal("upgrade of a missing queue created state or a worktree")
	}

	f.initPool(ifNew)
	if s := f.poolStatus(); s.Paused || !exists(filepath.Join(s.Builders[1].Path, ".git")) {
		t.Fatalf("fresh pool: %+v", s)
	}
	f.ok(f.task, "pause")
	unchanged := f.checkPoolUnchanged()
	for _, condition := range []string{ifNew, ifPaused} {
		f.checkPoolRefusal(condition, f.run(f.task, "init", "--builder-pool", condition))
	}
	f.ok(f.task, "init", "--builder-pool")
	f.ok(f.repo, "init")
	unchanged()
}

func TestConditionalPoolUpgradePreservesQueue(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.repo)
	unchanged := f.checkPoolUnchanged()
	for _, condition := range []string{ifNew, ifPaused} {
		f.checkPoolRefusal(condition, f.run(f.task, "init", "--builder-pool", condition))
	}
	unchanged()

	opts, argv := []string{"--request-id", "before-upgrade"}, fixtureArgv("say=original history")
	history, _ := f.submit(f.repo, opts, argv)
	f.waitDone(history)
	f.ok(f.task, "pause")
	pending, _ := f.submit(f.task, nil, fixtureArgv("say=queued before upgrade"))
	f.waitWorkerExit()
	pin := f.jobRef(pending)
	unchanged = f.checkPoolUnchanged()
	f.checkPoolRefusal(ifNew, f.run(f.repo, "init", "--builder-pool", ifNew))
	unchanged()

	f.ok(f.task, "init", ifPaused, "--builder-pool")
	s := f.poolStatus()
	if !s.Paused || s.Builders[0].Path != f.builder || f.job(pending).Phase != "queued" ||
		pin == "" || f.jobRef(pending) != pin || !strings.Contains(f.ok(f.repo, "logs", history).stdout, "original history") {
		t.Fatalf("upgrade changed pause, primary, history or queued job: %+v", s)
	}
	if replay, _ := f.submit(f.repo, opts, argv); replay != history {
		t.Fatalf("request replay changed from %s to %s", history, replay)
	}
	f.ok(f.repo, "resume")
	f.waitDone(pending)
}

func TestConditionalPoolRejectsMainAndPartialSetup(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.repo, "--use-main-worktree")
	f.ok(f.repo, "pause")
	unchanged := f.checkPoolUnchanged()
	for _, condition := range []string{ifNew, ifPaused} {
		f.checkPoolRefusal(condition, f.run(f.task, "init", "--builder-pool", condition))
	}
	unchanged()

	g := newFixture(t)
	g.initQueue(g.repo)
	g.ok(g.repo, "pause")
	unchanged = g.checkPoolUnchanged()
	for _, name := range []string{"state.json", "registration.json"} {
		path := filepath.Join(g.stateDir, name)
		if err := os.Rename(path, path+".saved"); err != nil {
			t.Fatal(err)
		}
		for _, condition := range []string{ifNew, ifPaused} {
			g.checkPoolRefusal(condition, g.run(g.task, "init", "--builder-pool", condition))
			if exists(path) {
				t.Fatalf("conditional setup recreated missing %s", name)
			}
		}
		if err := os.Rename(path+".saved", path); err != nil {
			t.Fatal(err)
		}
		unchanged()
	}
}

// startConditionalInit runs the real CLI from the linked worktree.
func (f *fixture) startConditionalInit(condition string, env ...string) (*os.Process, func() result) {
	f.t.Helper()
	return f.startPoolCommand(f.task, env, "init", "--builder-pool", condition)
}

func (f *fixture) startPoolCommand(dir string, env []string, args ...string) (*os.Process, func() result) {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.t.Context(), commandTimeout)
	cmd := f.command(ctx, dir, env, f.xq, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		cancel()
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() {
		cancel()
		if cmd.ProcessState == nil {
			_ = cmd.Wait()
		}
	})
	return cmd.Process, func() result {
		f.t.Helper()
		err := cmd.Wait()
		if ctx.Err() != nil || cmd.ProcessState == nil {
			f.t.Fatalf("xq %q failed to finish: %v, %v", args, err, ctx.Err())
		}
		return result{args: args, dir: dir, code: cmd.ProcessState.ExitCode(), stdout: stdout.String(), stderr: stderr.String()}
	}
}

func TestConditionalPoolCompetingInitAndResume(t *testing.T) {
	for _, condition := range []string{ifNew, ifPaused} {
		t.Run(condition, func(t *testing.T) {
			f := newFixture(t)
			if condition == ifPaused {
				f.initQueue(f.repo)
				f.ok(f.repo, "pause")
			}
			// Stop this setup immediately before acquiring setup.lock, after
			// discovery and any preliminary checks outside the transaction.
			entered, release := f.path("setup-entered"), f.releasePath("setup")
			script := fmt.Sprintf(`#!/bin/sh
if [ "$XQ_GATE_INIT" = 1 ] && [ "$*" = "--no-optional-locks --no-replace-objects rev-parse --absolute-git-dir" ]; then
  touch '%s'
  while [ ! -e '%s' ]; do sleep 0.02; done
fi
exec /usr/bin/git "$@"
`, entered, release)
			if err := os.WriteFile(filepath.Join(f.bin, "git"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			_, finish := f.startConditionalInit(condition, "XQ_GATE_INIT=1")
			f.awaitFile(entered)
			if condition == ifNew {
				f.initQueue(f.repo)
			} else {
				f.ok(f.repo, "resume")
			}
			unchanged := f.checkPoolUnchanged()
			f.release(release)
			f.checkPoolRefusal(condition, finish())
			unchanged()
			if f.status().Paused || exists(f.builder+"-2") {
				t.Fatal("setup silently upgraded the winning unpaused single")
			}
		})
	}
}

func TestConditionalPoolResumeDuringProvisioning(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.repo)
	f.ok(f.repo, "pause")
	entered, release, _ := f.holdGitFilter(f.builder + "-2")
	_, finish := f.startConditionalInit(ifPaused)
	f.awaitFile(entered)
	// A worker upgrading a legacy registration must be able to take
	// setup.lock. The existing queue is protected by maintenance at this point.
	setupLock, err := os.Open(filepath.Join(f.stateDir, "setup.lock"))
	if err != nil {
		t.Fatal(err)
	}
	err = syscall.Flock(int(setupLock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	setupLock.Close()
	if err != nil {
		t.Fatalf("paused upgrade retained the registration lock under worker ownership: %v", err)
	}
	path := filepath.Join(f.stateDir, "state.json")
	before := readFile(t, path)
	f.checkPoolRefusal(ifPaused, f.run(f.task, "init", "--builder-pool", ifPaused))
	r := f.refuse(f.repo, "resume")
	if !strings.Contains(r.stderr, "stay paused") || readFile(t, path) != before {
		t.Fatalf("resume bypassed the conditional maintenance reservation: %s", r)
	}
	// Once maintenance is reserved, startup must be available to clients
	// and setup must supervise their deadlines even while Git is blocked.
	due, _ := f.submit(f.repo, []string{"--wait-timeout=500ms"}, fixtureArgv("say=never launched"))
	if wait := f.run(f.task, "wait", due, "--timeout=5s"); wait.code != 1 || f.job(due).Outcome != "timed_out" {
		t.Fatalf("deadline stalled during conditional setup: %s", wait)
	}
	f.waitRefReleased(due)
	f.release(release)
	if r := finish(); r.code != 0 || !f.poolStatus().Paused {
		t.Fatalf("conditional promotion did not preserve pause: %s", r)
	}
	f.ok(f.repo, "resume")
}
