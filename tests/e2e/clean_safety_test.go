package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestCleanRefusesReplacedCheckout(t *testing.T) {
	for _, replaceRepo := range []bool{false, true} {
		name := "another linked checkout at the same path"
		if replaceRepo {
			name = "another repository and builder at the same paths"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.initQueue(f.repo)
			f.ok(f.repo, "pause")
			path := filepath.Join(f.stateDir, "cleanup-outputs", "owned")
			writeFile(t, path, "reviewed")
			writeFile(t, filepath.Join(f.stateDir, "cleanup-outputs.json"),
				`{"schema_version":1,"outputs":[{"name":"owned","kind":"artifact"}]}`)
			pre, _ := f.clean("--json")
			if pre.PreviewToken == "" || len(pre.Entries) != 1 {
				t.Fatal(pre)
			}

			f.git(f.repo, "worktree", "move", f.builder, filepath.Join(f.root, "saved-builder"))
			if replaceRepo {
				if err := os.Rename(f.repo, filepath.Join(f.root, "saved-repo")); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(f.other, f.repo); err != nil {
					t.Fatal(err)
				}
			}
			f.git(f.repo, "worktree", "add", "--detach", f.builder, "HEAD")
			r := f.refuse(f.repo, "clean", "--apply", "--if-preview", pre.PreviewToken, "--json")
			if r.stdout != "" || r.stderr == "" || readFile(t, path) != "reviewed" {
				t.Fatalf("stale approval after checkout replacement: %s", r)
			}
		})
	}
}

func (f *fixture) buildCleanupMarker(value string) cleanReport {
	t := f.t
	t.Helper()
	job, _ := f.submit(f.task, []string{"--isolated"}, fixtureArgv("slot-output="+value))
	if result, r := f.waitDone(job); result.Outcome != "succeeded" {
		t.Fatal(r)
	}
	f.ok(f.repo, "pause")
	f.waitWorkerExit()
	preview, _ := f.clean("--json")
	if len(preview.Entries) != 1 || preview.PreviewToken == "" {
		t.Fatalf("marker not eligible for cleanup: %+v", preview)
	}
	return preview
}

func TestCleanRequiresEveryCheckoutLock(t *testing.T) {
	f := newFixture(t)
	f.initPool()
	pre := f.buildCleanupMarker("build")
	dir := pre.Entries[0].Path
	// One slot owns the only output. A surviving Git process in either
	// checkout must prevent both guarded and direct cleanup.
	for _, slot := range f.poolStatus().Builders {
		t.Run(slot.ID, func(t *testing.T) {
			lock, err := os.OpenFile(filepath.Join(f.stateDir, slot.ID+".checkout.lock"), os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{
				{"clean", "--apply", "--if-preview", pre.PreviewToken, "--json"},
				{"clean", "--apply", "--json"},
			} {
				r := f.run(f.repo, args...)
				if r.code == 0 || r.stdout != "" || !strings.Contains(r.stderr, slot.ID) || !f.checkoutLockHeld(slot.ID) ||
					readFile(t, filepath.Join(dir, "artifact")) != "build" {
					t.Fatalf("cleanup with %s locked: %s", slot.ID, r)
				}
			}
		})
	}
	applied, _ := f.clean("--apply", "--if-preview", pre.PreviewToken, "--json")
	if !applied.Applied || exists(dir) || !f.poolStatus().ReadyToEdit {
		t.Fatalf("cleanup after releasing locks: %+v", applied)
	}
}

func TestCleanRetryAfterReadOnlyOutputRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission fixture requires an unprivileged user")
	}
	f := newFixture(t)
	f.initPool()
	pre := f.buildCleanupMarker("build")
	dir := pre.Entries[0].Path
	root := filepath.Dir(dir)
	t.Cleanup(func() { _ = os.Chmod(root, 0700) })
	if err := os.Chmod(root, 0500); err != nil {
		t.Fatal(err)
	}
	r := f.refuse(f.repo, "clean", "--apply", "--if-preview", pre.PreviewToken, "--json")
	var partial cleanReport
	if err := json.Unmarshal([]byte(r.stdout), &partial); err != nil || !partial.Applied ||
		len(partial.Failures) != 1 || partial.Failures[0].Path != dir || readFile(t, filepath.Join(dir, "artifact")) != "build" {
		t.Fatalf("reported failure for unwritable parent: %s", r)
	}
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	retry, _ := f.clean("--json")
	f.ok(f.repo, "resume")
	after := f.buildCleanupMarker("second")
	if readFile(t, filepath.Join(dir, "artifact")) != "second" {
		t.Fatal("second build did not reuse the slot")
	}
	if len(retry.Entries) != 1 || retry.Entries[0].Path != dir || after.Entries[0].Path != dir {
		t.Fatalf("slot ownership lost after failed removal: retry %+v, after another build %+v", retry, after)
	}
	if result, _ := f.clean("--apply", "--if-preview", after.PreviewToken, "--json"); !result.Applied || exists(dir) {
		t.Fatalf("retry failed: %+v", result)
	}
}
