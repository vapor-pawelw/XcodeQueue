package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// Stop the selected Git probe inside the builder. An empty path matches the
// first dedicated builder during init, before the fixture knows its path.
func (f *fixture) holdBuilderProbe(dir, probe string, nth int) (hit, release string) {
	f.t.Helper()
	return f.gateBuilderProbe(dir, probe, nth, false)
}

// When after is true the real Git process has already resolved its paths,
// but the caller has not yet received its result.
func (f *fixture) gateBuilderProbe(dir, probe string, nth int, after bool) (hit, release string) {
	f.t.Helper()
	pattern := fmt.Sprintf("%q", dir)
	if dir == "" {
		pattern = `"$HOME"/.local/share/xcodequeue/builders/*`
	}
	hit, release = f.path("probe"), f.releasePath("probe")
	script := fmt.Sprintf(`#!/bin/sh
set -eu
case "$PWD" in %s)
  case "$*" in *%q*)
    echo x >> "%s"
    if [ "$(wc -l < "%s")" -eq %d ]; then
      after=%t
      if "$after"; then /usr/bin/git "$@"; fi
      echo "$PWD" > "%s.tmp"
      mv "%s.tmp" "%s"
      while [ ! -e "%s" ]; do sleep 0.02; done
      if "$after"; then exit 0; fi
    fi ;;
  esac ;;
esac
exec /usr/bin/git "$@"
`, pattern, probe, f.path("calls"), f.path("calls"), nth, after, hit, hit, hit, release)
	if err := os.WriteFile(filepath.Join(f.bin, "git"), []byte(script), 0o700); err != nil {
		f.t.Fatal(err)
	}
	return hit, release
}

func TestSingleBuilderLateCheckoutExchange(t *testing.T) {
	for _, tc := range []struct {
		name, barrier string
		probe         int
		atBase        bool
	}{
		// Staging opens the checkout for preflight, preparation, then switch.
		{"stage", "claimed", 3, true},
		{"launch journal", "launch", 1, false},
		{"launch", "launch", 2, false},
		// Restoration opens it on entry, before switching and on completion.
		{"restore", "restore", 2, false},
		{"finish restore", "restore", 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.initQueue(f.repo)
			base := f.git(f.builder, "rev-parse", "HEAD")
			target := f.commit(f.task, "README.md", "task\n", "change builder content")
			want := target
			if tc.atBase {
				want = base
			}
			other, saved := filepath.Join(f.root, "replacement"), filepath.Join(f.root, "saved")
			f.git(f.repo, "worktree", "add", "--detach", other, want)
			f.hold(tc.barrier)
			ran := f.path("launched")
			id, _ := f.submit(f.task, nil, fixtureArgv("touch="+ran))
			f.reached(tc.barrier)
			f.ok(f.task, "pause")
			hit, release := f.holdBuilderProbe(f.builder, "config --type=bool --get core.sparseCheckout", tc.probe)
			f.unhold(tc.barrier)
			f.awaitFile(hit)
			if f.git(f.builder, "rev-parse", "HEAD") != want {
				t.Fatal("unexpected checkout at Git probe")
			}
			var state *os.File
			if tc.name == "launch journal" {
				// Let verification finish, then exchange the checkout while
				// launch intent is waiting to be written to the state file.
				var err error
				state, err = os.Open(filepath.Join(f.stateDir, "state.lock"))
				if err != nil {
					t.Fatal(err)
				}
				defer state.Close()
				if err := syscall.Flock(int(state.Fd()), syscall.LOCK_EX); err != nil {
					t.Fatal(err)
				}
				f.release(release)
				f.eventually("verification finished", func() (bool, string) {
					return !f.checkoutLockHeld("slot-1"), "checkout still held"
				})
			}
			f.git(f.repo, "worktree", "move", f.builder, saved)
			f.git(f.repo, "worktree", "move", other, f.builder)
			if state != nil {
				if err := syscall.Flock(int(state.Fd()), syscall.LOCK_UN); err != nil {
					t.Fatal(err)
				}
			} else {
				f.release(release)
			}
			f.waitDone(id)
			f.waitWorkerExit()
			if exists(ran) != (tc.barrier == "restore") || f.jobRef(id) != target || f.status().ReadyToEdit ||
				f.git(f.builder, "rev-parse", "HEAD") != want || f.git(saved, "rev-parse", "HEAD") != want {
				t.Fatal("worktree exchange redirected a switch or launch, or lost its recovery evidence")
			}
			f.git(f.repo, "worktree", "move", f.builder, other)
			f.git(f.repo, "worktree", "move", saved, f.builder)
			f.ok(f.repo, "recover")
			f.waitRefReleased(id)
			if f.git(f.builder, "rev-parse", "HEAD") != base || f.git(other, "rev-parse", "HEAD") != want {
				t.Fatal("recovery did not restore just the registered builder")
			}
		})
	}
}

func TestSingleBuilderRechecksIdlePreflight(t *testing.T) {
	f, id := cancelSingleBuilderWithBusyLock(t)
	f.waitWorkerExit()
	other, saved := filepath.Join(f.root, "replacement"), filepath.Join(f.root, "saved")
	f.git(f.repo, "worktree", "add", "--detach", other, "HEAD")
	hit, release := f.holdBuilderProbe(f.builder, "diff-tree --raw", 1)
	cmd := f.command(t.Context(), f.task, nil, f.xq, "recover")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	f.awaitFile(hit)
	f.git(f.repo, "worktree", "move", f.builder, saved)
	f.git(f.repo, "worktree", "move", other, f.builder)
	f.release(release)
	if err := cmd.Wait(); err == nil || f.jobRef(id) == "" || f.status().ReadyToEdit {
		t.Fatal("idle preflight cleared a block for an exchanged builder")
	}
	f.git(f.repo, "worktree", "move", f.builder, other)
	f.git(f.repo, "worktree", "move", saved, f.builder)
	f.ok(f.task, "recover")
	f.waitRefReleased(id)
}

func TestBuilderSetupRejectsExchangeDuringBinding(t *testing.T) {
	for _, slot := range []string{"primary", "second"} {
		t.Run(slot, func(t *testing.T) {
			f := newFixture(t)
			other, saved := filepath.Join(f.root, "replacement"), filepath.Join(f.root, "saved")
			f.git(f.repo, "worktree", "add", "--detach", other, "HEAD")
			writeFile(t, filepath.Join(other, "README.md"), "local edits\n")
			args := []string{"init"}
			var path string
			if slot == "second" {
				f.initQueue(f.repo)
				args = append(args, "--builder-pool")
				path = f.builder + "-2"
			}
			hit, release := f.holdBuilderProbe(path, "rev-parse --path-format=absolute --git-common-dir", 1)
			cmd := f.command(t.Context(), f.repo, nil, f.xq, args...)
			var stderr strings.Builder
			cmd.Stderr = &stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			f.awaitFile(hit)
			builder := strings.TrimSpace(readFile(t, hit))
			if !strings.HasPrefix(builder, f.home+"/") {
				t.Fatal("unexpected builder path")
			}
			f.git(f.repo, "worktree", "move", builder, saved)
			f.git(f.repo, "worktree", "move", other, builder)
			f.release(release)
			if err := cmd.Wait(); err == nil || !strings.Contains(stderr.String(), "worktree identity changed") {
				t.Fatalf("setup failed to reject the exchanged root: %v %s", err, stderr.String())
			}
			if got := readFile(t, filepath.Join(builder, "README.md")); got != "local edits\n" {
				t.Fatalf("setup discarded edits in the replacement: %q", got)
			}
			f.refuse(f.repo, args...)
		})
	}
}

func TestBuilderLockCheckedAfterGitProbe(t *testing.T) {
	const commonDir = "rev-parse --path-format=absolute --git-common-dir"
	replaceLock := func(t *testing.T, f *fixture, slot string) {
		t.Helper()
		lock := filepath.Join(f.stateDir, slot+".checkout.lock")
		if err := os.Rename(lock, f.path("original-lock")); err != nil {
			t.Fatal(err)
		}
		writeFile(t, lock, "")
	}

	t.Run("restore", func(t *testing.T) {
		f := newFixture(t)
		f.initQueue(f.repo)
		target := f.commit(f.task, "README.md", "task\n", "change builder content")
		f.hold("restore")
		id, _ := f.submit(f.task, nil, fixtureArgv("say=build"))
		f.reached("restore")
		f.ok(f.task, "pause")
		hit, release := f.holdBuilderProbe(f.builder, commonDir, 2)
		f.unhold("restore")
		f.awaitFile(hit)
		replaceLock(t, f, "slot-1")
		f.release(release)
		f.waitDone(id)
		f.waitWorkerExit()
		if f.git(f.builder, "rev-parse", "HEAD") != target || f.jobRef(id) != target {
			t.Fatal("restoration switched commits or released the pin after losing the checkout lock")
		}
		if err := os.Rename(f.path("original-lock"), filepath.Join(f.stateDir, "slot-1.checkout.lock")); err != nil {
			t.Fatal(err)
		}
		f.ok(f.task, "recover")
		f.waitRefReleased(id)
	})

	t.Run("second slot setup", func(t *testing.T) {
		f := newFixture(t)
		f.initQueue(f.repo)
		slot := f.builder + "-2"
		// The second probe verifies the created slot just before Git reset.
		hit, release := f.holdBuilderProbe(slot, commonDir, 2)
		cmd := f.command(t.Context(), f.repo, nil, f.xq, "init", "--builder-pool")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		f.awaitFile(hit)
		replaceLock(t, f, "slot-2")
		f.release(release)
		if err := cmd.Wait(); err == nil || exists(filepath.Join(slot, "README.md")) {
			t.Fatalf("setup populated the second slot after losing its lock: %v", err)
		}
	})
}

func TestSingleBuilderRejectsChangedGitFileDuringDiscovery(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.repo)
	target := f.commit(f.task, "README.md", "task\n", "change builder content")
	other := filepath.Join(f.root, "replacement")
	f.git(f.repo, "worktree", "add", "--detach", other, target)
	dotGit := filepath.Join(f.builder, ".git")
	original := readFile(t, dotGit)
	f.hold("restore")
	id, _ := f.submit(f.task, nil, fixtureArgv("say=build"))
	f.reached("restore")
	f.ok(f.task, "pause")
	hit, release := f.holdBuilderProbe(f.builder, "rev-parse --path-format=absolute --git-common-dir", 2)
	f.unhold("restore")
	f.awaitFile(hit)
	// The root, original admin directory, backlink and lock all still match.
	// Only the forward pointer now selects the other worktree's HEAD and index.
	writeFile(t, dotGit, readFile(t, filepath.Join(other, ".git")))
	f.release(release)
	f.waitDone(id)
	f.waitWorkerExit()
	if f.git(other, "rev-parse", "HEAD") != target || readFile(t, filepath.Join(f.builder, "README.md")) != "task\n" ||
		f.jobRef(id) != target {
		t.Fatal("restoration followed a changed .git pointer or lost the pin")
	}
	writeFile(t, dotGit, original)
	f.ok(f.task, "recover")
	f.waitRefReleased(id)
}
