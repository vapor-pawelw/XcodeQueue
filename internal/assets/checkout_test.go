package assets

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"xcodequeue/internal/checkoutlock"
	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
	"xcodequeue/internal/worktreeid"
)

// Index 0 models a single builder. Index 1 uses the pool's second linked
// checkout and lock, with the common inode omitted as in pool state.
func bindAssetBuilder(t testing.TB, request *ports.AssetRequest, slot int) {
	t.Helper()
	reg := &request.Registration
	reg.Repository.StateDir = t.TempDir()
	b := reg.PoolBuilder(slot)
	common := b.GitCommonDir
	if slot != 0 {
		runGit(t, reg.Repository.MainWorktree, "worktree", "add", "--detach", b.Path, request.Commit)
		common = ""
	}
	gitDir := strings.TrimSpace(runGit(t, b.Path, "rev-parse", "--absolute-git-dir"))
	ctx, release, err := checkoutlock.Acquire(t.Context(), b)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	b.Identity, err = worktreeid.Capture(b.Path, gitDir, common, checkoutlock.Identity(ctx, b))
	if err != nil {
		t.Fatal(err)
	}
	reg.Builder = b
}

func TestAssetCheckoutLockScope(t *testing.T) {
	raw, payload := vendorFixture(t)
	req := stagedRepo(t, map[string][]byte{vendorPath: raw})
	seedCache(t, req, "lfs", raw, payload)
	bindAssetBuilder(t, &req, 1)
	b := req.Registration.Builder
	name := filepath.Join(b.Path, vendorPath)
	owner, release, err := checkoutlock.Acquire(t.Context(), b)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Millisecond)
	defer cancel()
	if diags, err := (Materializer{}).Materialize(ctx, req); err != context.DeadlineExceeded || len(diags) != 0 {
		t.Fatalf("interrupted lock wait: %v, %v", diags, err)
	}
	diags, err := (Materializer{}).Materialize(t.Context(), req)
	if !errors.Is(err, checkoutlock.ErrUnverified) || !errors.Is(err, syscall.EWOULDBLOCK) || len(diags) != 0 {
		t.Fatalf("busy slot: %v, %v", diags, err)
	}
	assertFile(t, name, raw)
	release()
	if _, err := (Materializer{}).Materialize(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	assertFile(t, name, payload)

	// A stale context must not authorize a write, even if the same inode is
	// now held by another checkout operation.
	current, unlock, err := checkoutlock.Acquire(t.Context(), b)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	for _, caller := range []context.Context{t.Context(), owner} {
		if err := RestorePointers(caller, b, req.Commit, []string{vendorPath}); !errors.Is(err, checkoutlock.ErrUnverified) {
			t.Fatalf("restoration without ownership: %v", err)
		}
		assertFile(t, name, payload)
	}
	if err := RestorePointers(current, b, req.Commit, []string{vendorPath}); err != nil {
		t.Fatal(err)
	}
	if err := checkoutlock.CheckHeld(current, b); err != nil {
		t.Fatalf("restoration released the checkout owner's lock: %v", err)
	}
	assertFile(t, name, raw)
}

func TestAssetLockReplacedBeforeRename(t *testing.T) {
	for _, step := range []string{"materialize", "restore"} {
		t.Run(step, func(t *testing.T) {
			raw, payload := vendorFixture(t)
			const missing = "Vendor/0-missing.bin"
			req := stagedRepo(t, map[string][]byte{
				missing:                pointerFor([]byte("absent")),
				vendorPath:             raw,
				"Vendor/z-missing.bin": pointerFor([]byte("later")),
			})
			cache := seedCache(t, req, "lfs", raw, payload)
			req.Materialized = make(map[string]model.LFSPayload)
			bindAssetBuilder(t, &req, 0)
			b := req.Registration.Builder
			name := filepath.Join(b.Path, vendorPath)
			dir := filepath.Dir(name)
			original := b.MutationLock + ".original"
			ctx := duringCopy{Context: t.Context(), dir: dir, onWrite: sync.OnceFunc(func() {
				lock, err := os.Open(b.MutationLock)
				if err != nil {
					t.Fatal(err)
				}
				defer lock.Close()
				if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
					t.Fatalf("checkout lock was not held during %s: %v", step, err)
				}
				if err := os.Rename(b.MutationLock, original); err != nil {
					t.Fatal(err)
				}
				write(t, b.MutationLock, nil)
			})}
			if step == "materialize" {
				diags, err := (Materializer{}).Materialize(ctx, req)
				if !errors.Is(err, checkoutlock.ErrUnverified) || errors.Is(err, ports.ErrAssetsMissing) ||
					len(diags) != 1 || diags[0].Path != missing || len(req.Materialized) != 0 {
					t.Fatalf("lost lock after missing object: %v, %v, %v", diags, err, req.Materialized)
				}
				assertFile(t, name, raw)
			} else {
				write(t, name, payload)
				held, release, err := checkoutlock.Acquire(ctx, b)
				if err != nil {
					t.Fatal(err)
				}
				err = RestorePointers(held, b, req.Commit, []string{vendorPath})
				release()
				if !errors.Is(err, checkoutlock.ErrUnverified) {
					t.Fatalf("lost lock during restoration: %v", err)
				}
				assertFile(t, name, payload)
			}
			assertFile(t, cache, payload)
			assertNoTemporaryFiles(t, dir)
			b.MutationLock = original
			if err := checkoutlock.VerifyIdle(t.Context(), b); err != nil {
				t.Fatalf("original lock after replacement: %v", err)
			}
		})
	}
}

func TestAssetWorktreeMovedDuringCopy(t *testing.T) {
	raw, payload := vendorFixture(t)
	req := stagedRepo(t, map[string][]byte{vendorPath: raw})
	seedCache(t, req, "lfs", raw, payload)
	main := req.Registration.Repository.MainWorktree
	runGit(t, main, "switch", "--detach", req.Commit)
	req.Registration.Builder = model.Builder{Path: main, Mode: model.BuilderMain}
	bindAssetBuilder(t, &req, 0)
	b := req.Registration.Builder
	saved := b.Path + ".saved"
	ctx := duringCopy{Context: t.Context(), dir: filepath.Dir(filepath.Join(b.Path, vendorPath)), onWrite: sync.OnceFunc(func() {
		if err := os.Rename(b.Path, saved); err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(b.Path, vendorPath), raw)
	})}
	if _, err := (Materializer{}).Materialize(ctx, req); !errors.Is(err, ports.ErrCheckoutUnsafe) || errors.Is(err, checkoutlock.ErrUnverified) {
		t.Fatalf("moved builder: %v", err)
	}
	for _, path := range []string{saved, b.Path} {
		assertFile(t, filepath.Join(path, vendorPath), raw)
		assertNoTemporaryFiles(t, filepath.Join(path, "Vendor"))
	}
}

func TestAssetCommonDirectoryChanged(t *testing.T) {
	for _, step := range []string{"after discovery", "materialize", "restore"} {
		t.Run(step, func(t *testing.T) {
			raw, payload := vendorFixture(t)
			req := stagedRepo(t, map[string][]byte{vendorPath: raw})
			seedCache(t, req, "lfs", raw, payload)
			bindAssetBuilder(t, &req, 1)
			b := req.Registration.Builder
			file := filepath.Join(b.Path, vendorPath)
			// A bare clone has an identical commit. Checking HEAD alone
			// cannot establish which repository owns the LFS inputs.
			other := filepath.Join(t.TempDir(), "copy.git")
			runGit(t, b.Path, "clone", "--bare", "--local", req.Registration.Repository.MainWorktree, other)
			redirect := func() {
				write(t, filepath.Join(b.Identity.GitDir, "commondir"), []byte(other+"\n"))
				got := strings.TrimSpace(runGit(t, b.Path, "rev-parse", "--path-format=absolute", "--git-common-dir"))
				if !os.SameFile(stat(t, got), stat(t, other)) {
					t.Fatal("fixture did not switch repositories")
				}
			}
			ctx := duringCopy{Context: t.Context(), dir: filepath.Dir(file), onWrite: sync.OnceFunc(redirect)}
			var err error
			want := raw
			switch step {
			case "after discovery":
				redirect()
				var root *builderRoot
				root, err = openBuilderRoot(t.Context(), b, req.Commit)
				if root != nil {
					root.Close()
				}
			case "materialize":
				_, err = (Materializer{}).Materialize(ctx, req)
			case "restore":
				want = payload
				write(t, file, payload)
				held, release, lockErr := checkoutlock.Acquire(ctx, b)
				if lockErr != nil {
					t.Fatal(lockErr)
				}
				defer release()
				err = RestorePointers(held, b, req.Commit, []string{vendorPath})
			}
			if !errors.Is(err, ports.ErrCheckoutUnsafe) {
				t.Fatalf("changed common directory: %v", err)
			}
			assertFile(t, file, want)
			assertNoTemporaryFiles(t, filepath.Dir(file))
		})
	}
}

func TestAssetGitFileReplacedDuringCopy(t *testing.T) {
	raw, payload := vendorFixture(t)
	req := stagedRepo(t, map[string][]byte{vendorPath: raw})
	seedCache(t, req, "lfs", raw, payload)
	bindAssetBuilder(t, &req, 1)
	b := req.Registration.Builder
	name := filepath.Join(b.Path, vendorPath)
	for _, tc := range []struct {
		name        string
		path        string
		replaceLock bool
	}{
		{"gitfile", filepath.Join(b.Path, ".git"), false},
		{"backlink", filepath.Join(b.Identity.GitDir, "gitdir"), false},
		{"common directory link", filepath.Join(b.Identity.GitDir, "commondir"), false},
		{"HEAD", filepath.Join(b.Identity.GitDir, "HEAD"), false},
		{"HEAD and lock", filepath.Join(b.Identity.GitDir, "HEAD"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Even a same-content replacement invalidates the earlier probe.
			data := read(t, tc.path)
			ctx := duringCopy{Context: t.Context(), dir: filepath.Dir(name), onWrite: sync.OnceFunc(func() {
				if err := os.Rename(tc.path, tc.path+".original"); err != nil {
					t.Fatal(err)
				}
				write(t, tc.path, data)
				if tc.replaceLock {
					if err := os.Rename(b.MutationLock, b.MutationLock+".original"); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(b.MutationLock+".original", b.MutationLock); err != nil {
						t.Fatal(err)
					}
				}
			})}
			_, err := (Materializer{}).Materialize(ctx, req)
			if !errors.Is(err, ports.ErrCheckoutUnsafe) || errors.Is(err, checkoutlock.ErrUnverified) != tc.replaceLock {
				t.Fatalf("replaced %s: %v", tc.path, err)
			}
			assertFile(t, name, raw)
			assertNoTemporaryFiles(t, filepath.Dir(name))
		})
	}
}
