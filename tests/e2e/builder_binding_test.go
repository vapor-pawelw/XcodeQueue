package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"xcodequeue/internal/model"
)

func TestBuilderSetupPreservesTaskIndex(t *testing.T) {
	for _, slot := range []string{"primary", "second"} {
		for _, when := range []string{"after discovery", "at checkout", "admin at index creation", "root at checkout"} {
			t.Run(slot+"/"+when, func(t *testing.T) {
				f := newFixture(t)
				args := []string{"init"}
				var path string
				if slot == "second" {
					f.initQueue(f.repo)
					f.ok(f.task, "pause")
					args = append(args, "--builder-pool", ifPaused)
					path = f.builder + "-2"
				}

				readme := filepath.Join(f.task, "README.md")
				writeFile(t, readme, "staged only\n")
				f.git(f.task, "add", "README.md")
				writeFile(t, readme, "working copy\n")
				probe, nth := "rev-parse --absolute-git-dir", 2
				switch when {
				case "at checkout", "root at checkout":
					probe, nth = "checkout-index --all", 1
				case "admin at index creation":
					probe, nth = "read-tree HEAD", 1
				}
				hit, release := f.gateBuilderProbe(path, probe, nth, when == "after discovery")
				_, finish := f.startPoolCommand(f.task, nil, args...)
				f.awaitFile(hit)
				root := strings.TrimSpace(readFile(t, hit))
				if !strings.HasPrefix(root, f.home+"/") {
					t.Fatalf("unexpected builder %q", root)
				}
				restore := f.redirectNewBuilder(root, when)
				f.release(release)
				result := finish()
				restore()
				if result.code == 0 || f.git(f.task, "show", ":README.md") != "staged only" ||
					readFile(t, readme) != "working copy\n" {
					t.Fatalf("setup accepted a redirected builder or modified the task: %s", result)
				}
				if when == "after discovery" && exists(filepath.Join(root, "README.md")) {
					t.Fatal("setup populated a builder whose .git changed during discovery")
				}
			})
		}
	}
}

func (f *fixture) redirectNewBuilder(root, when string) func() {
	f.t.Helper()
	saved := filepath.Join(f.root, "saved")
	switch when {
	case "root at checkout":
		f.git(f.repo, "worktree", "move", root, saved)
		f.git(f.repo, "worktree", "move", f.task, root)
		return func() {
			f.git(f.repo, "worktree", "move", root, f.task)
			f.git(f.repo, "worktree", "move", saved, root)
		}
	case "admin at index creation":
		admin := f.git(root, "rev-parse", "--absolute-git-dir")
		task := f.git(f.task, "rev-parse", "--absolute-git-dir")
		rename := func(from, to string) {
			f.t.Helper()
			if err := os.Rename(from, to); err != nil {
				f.t.Fatal(err)
			}
		}
		rename(admin, saved)
		rename(task, admin)
		return func() {
			rename(admin, task)
			rename(saved, admin)
		}
	default:
		dot := filepath.Join(root, ".git")
		original := readFile(f.t, dot)
		writeFile(f.t, dot, readFile(f.t, filepath.Join(f.task, ".git")))
		return func() { writeFile(f.t, dot, original) }
	}
}

func TestIdlePoolRechecksOwnershipAfterDiff(t *testing.T) {
	for _, tc := range []struct {
		command string
		slot    int
	}{
		{"status", 1}, {"doctor", 1}, {"recover", 1},
		// The first slot must still match when the second check finishes.
		{"status", 0}, {"recover", 0},
	} {
		t.Run(tc.command+"/"+model.SlotID(tc.slot), func(t *testing.T) {
			f := newFixture(t)
			f.initPool()
			f.ok(f.task, "pause")
			slots := f.poolStatus().Builders
			other, saved := filepath.Join(f.root, "other-builder"), filepath.Join(f.root, "saved")
			f.git(f.repo, "worktree", "add", "--detach", other, "HEAD")
			hit, release := f.holdBuilderProbe(slots[1].Path, "diff-tree --raw", 1)
			args := []string{tc.command}
			if tc.command != "recover" {
				args = append(args, "--json")
			}
			_, finish := f.startPoolCommand(f.task, nil, args...)
			f.awaitFile(hit)
			f.git(f.repo, "worktree", "move", slots[tc.slot].Path, saved)
			f.git(f.repo, "worktree", "move", other, slots[tc.slot].Path)
			f.release(release)
			result := finish()
			if tc.command == "recover" {
				if result.code == 0 {
					t.Fatalf("idle recovery cleared a displaced slot: %s", result)
				}
				return
			}
			var status model.QueueStatus
			if err := json.Unmarshal([]byte(result.stdout), &status); err != nil {
				t.Fatal(err, result)
			}
			if status.ReadyToEdit || len(status.Builders) != len(slots) ||
				status.Builders[tc.slot].BlockReason == nil || !status.Builders[1-tc.slot].CheckoutVerified ||
				(tc.command == "doctor") != (result.code != 0) {
				t.Fatalf("expected a diagnostic for just the displaced builder: %s", result)
			}
		})
	}
}
