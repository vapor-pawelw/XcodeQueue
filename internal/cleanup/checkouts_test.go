package cleanup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// Keep every child, its inode and its path. Only the directory itself changes.
func replaceDirectory(t *testing.T, path string) {
	t.Helper()
	old := path + "-saved"
	requireOK(t, os.Rename(path, old))
	requireOK(t, os.Mkdir(path, 0700))
	children, err := os.ReadDir(old)
	requireOK(t, err)
	for _, child := range children {
		requireOK(t, os.Rename(filepath.Join(old, child.Name()), filepath.Join(path, child.Name())))
	}
}

func TestGuardBindsPhysicalDirectories(t *testing.T) {
	for _, change := range []string{"main", "common", "builder", "admin"} {
		t.Run(change, func(t *testing.T) {
			f := setup(t, model.BuilderDedicated)
			f.pause(t)
			f.inventory(t, output{"first", "artifact"})
			writeFile(t, f.output("first"), "keep")
			admin, err := linkedGitDir(f.reg.Builder.Path)
			requireOK(t, err)
			token := f.previewToken(t)
			path := map[string]string{
				"main": f.reg.Repository.MainWorktree, "common": f.reg.Repository.GitCommonDir,
				"builder": f.reg.Builder.Path, "admin": admin,
			}[change]
			replaceDirectory(t, path)
			if token == f.previewToken(t) {
				t.Fatal("identical token after replacing a physical directory")
			}
			code, stdout, stderr := command(t.Context(), f, "--apply", "--if-preview", token, "--json")
			if code != 1 || stdout != "" || !strings.Contains(stderr, "preview changed") || f.snapshot(t).Maintenance != nil {
				t.Fatalf("changed checkout: %d %q %q", code, stdout, stderr)
			}
			if data, err := os.ReadFile(f.output("first")); err != nil || string(data) != "keep" {
				t.Fatalf("artifact changed: %q, %v", data, err)
			}
		})
	}
}

func TestSingleCleanupRequiresExistingLockToBeIdle(t *testing.T) {
	f := setup(t, model.BuilderDedicated)
	f.pause(t)
	f.inventory(t, output{"first", "artifact"})
	writeFile(t, f.output("first"), "keep")
	name := f.reg.PoolBuilder(0).MutationLock
	lock, err := os.OpenFile(name, os.O_CREATE|os.O_RDWR, 0600)
	requireOK(t, err)
	defer lock.Close()
	requireOK(t, syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB))
	token := f.previewToken(t) // A read-only preview does not take this lock.
	for _, guard := range []string{token, ""} {
		report, err := clean(t.Context(), f.reg, f.s, testOwner, nil, true, guard)
		if !errors.Is(err, ports.ErrMaintenanceDenied) || report != nil || f.snapshot(t).Maintenance != nil {
			t.Fatalf("cleanup with an active checkout lock: %+v, %v", report, err)
		}
	}
	requireOK(t, syscall.Flock(int(lock.Fd()), syscall.LOCK_UN))
	requireOK(t, os.Rename(name, name+"-original"))
	writeFile(t, name, "")
	if code, _, _ := command(t.Context(), f, "--apply", "--if-preview", token); code != 1 {
		t.Fatal("accepted a replacement lock")
	}
	if data, err := os.ReadFile(f.output("first")); err != nil || string(data) != "keep" {
		t.Fatalf("artifact changed: %q, %v", data, err)
	}
}

func TestLinkedGitDirAndLegacyCheckoutLock(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	requireOK(t, err)
	builder := model.Builder{Path: filepath.Join(root, "builder"), MutationLock: filepath.Join(root, "slot-1.checkout.lock")}
	admin := filepath.Join(root, "relative admin")
	requireOK(t, os.Mkdir(admin, 0700))
	gitfile := filepath.Join(builder.Path, ".git")
	writeFile(t, gitfile, "gitdir: ../relative admin\n")
	id, err := captureCheckout(builder, true)
	requireOK(t, err)
	if id.GitDir != admin || id.Admin.Inode == 0 || id.Root.Inode == 0 || id.Lock.Inode != 0 {
		t.Fatalf("legacy identity: %+v", id)
	}
	if _, err := os.Lstat(builder.MutationLock); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("inspection created a lock: %v", err)
	}
	if _, err := captureCheckout(builder, false); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pool accepted a missing checkout lock: %v", err)
	}
	requireOK(t, os.Rename(gitfile, gitfile+"-saved"))
	requireOK(t, os.Symlink(gitfile+"-saved", gitfile))
	if _, err := captureCheckout(builder, true); err == nil {
		t.Fatal("followed a substituted gitfile symlink")
	}
}

func TestApplyHoldsPoolLocksAndRechecksPhysicalBinding(t *testing.T) {
	f := poolFixture(t)
	f.inventory(t, output{"first", "artifact"})
	writeFile(t, f.output("first"), "keep")
	token := f.previewToken(t)
	verified := 0
	verify := func(_ context.Context, reg model.Registration, index int) error {
		verified++
		if f.snapshot(t).Maintenance == nil {
			t.Fatal("checkout verification outside maintenance")
		}
		for i := range model.PoolSize {
			lock, err := os.OpenFile(reg.PoolBuilder(i).MutationLock, os.O_RDWR, 0)
			requireOK(t, err)
			defer lock.Close()
			if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
				t.Fatalf("slot %d lock not held by cleanup: %v", i+1, err)
			}
		}
		if index == model.PoolSize-1 {
			// Simulate an external replacement during the operation, after
			// the initial binding was captured under the lease.
			replaceDirectory(t, reg.Repository.GitCommonDir)
		}
		return nil
	}
	report, err := clean(t.Context(), f.reg, f.s, testOwner, verify, true, token)
	if !errors.Is(err, ports.ErrMaintenanceDenied) || report != nil || verified != model.PoolSize || f.snapshot(t).Maintenance != nil {
		t.Fatalf("changed repository during apply: %+v, %v, checks=%d", report, err, verified)
	}
	if data, err := os.ReadFile(f.output("first")); err != nil || string(data) != "keep" {
		t.Fatalf("artifact changed: %q, %v", data, err)
	}
}
