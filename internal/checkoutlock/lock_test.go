package checkoutlock

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"xcodequeue/internal/model"
)

func holdLock(t testing.TB) (model.Builder, context.Context, func()) {
	t.Helper()
	root := t.TempDir()
	builder := model.Builder{Path: root, MutationLock: filepath.Join(root, "slot-1.checkout.lock")}
	ctx, release, err := Acquire(t.Context(), builder)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	builder.Identity.Lock = Identity(ctx, builder)
	if builder.Identity.Lock.Inode == 0 {
		t.Fatal("no lock identity recorded during setup")
	}
	return builder, ctx, release
}

func TestAcquireWaitsForInheritedGitLock(t *testing.T) {
	builder, owner, release := holdLock(t)
	// Keep a real Git child alive on stdin after closing the worker's copy.
	git := exec.CommandContext(t.Context(), "git", "hash-object", "--stdin")
	git.Dir = builder.Path
	git.Env = []string{"HOME=" + builder.Path, "GIT_CONFIG_NOSYSTEM=1", "PATH=" + os.Getenv("PATH")}
	Inherit(owner, git)
	input, err := git.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := git.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		input.Close()
		if err := git.Wait(); err != nil {
			t.Errorf("git hash-object: %v", err)
		}
	}()
	release()

	// Waiting out the grace period must leave Git's lock intact.
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := VerifyIdle(ctx, builder); !errors.Is(err, ErrUnverified) || !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("while Git owns the lock: %v", err)
	}
	timer := time.AfterFunc(20*time.Millisecond, func() { input.Close() })
	defer timer.Stop()
	held, unlock, err := Acquire(ctx, builder)
	if err != nil {
		t.Fatalf("after a short Git release delay: %v", err)
	}
	defer unlock()
	if timer.Stop() {
		t.Fatal("acquired the lock before Git was released")
	}
	if id := Identity(held, builder); id != builder.Identity.Lock {
		t.Fatalf("acquired lock %v, want %v", id, builder.Identity.Lock)
	}
}

func TestAcquireRefusesInvalidIdentityImmediately(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		builder, _, _ := holdLock(t)
		start := time.Now()
		if err := CheckIdentity(builder); err != nil {
			t.Fatalf("read-only diagnostic while held: %v", err)
		}
		builder.Identity.Lock.Inode++
		err := VerifyIdle(t.Context(), builder)
		if !errors.Is(err, ErrUnverified) || !errors.Is(err, errReplaced) || time.Since(start) != 0 {
			t.Fatalf("mismatched lock identity took %s and returned %v", time.Since(start), err)
		}
	})
}

func TestAcquireCanceledBeforeSetup(t *testing.T) {
	root := t.TempDir()
	builder := model.Builder{Path: root, MutationLock: filepath.Join(root, "new.lock")}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := VerifyIdle(ctx, builder); !errors.Is(err, ErrUnverified) || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled setup: %v", err)
	}
	if _, err := os.Lstat(builder.MutationLock); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("canceled setup touched the lock: %v", err)
	}
}

func TestAcquireContentionLimits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		builder, _, release := holdLock(t)
		if elapsed := time.Since(start); elapsed != 0 {
			t.Fatalf("uncontended acquisition waited %s", elapsed)
		}
		for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
			start = time.Now()
			const limit = 12 * time.Millisecond
			var ctx context.Context
			var cancel context.CancelFunc
			if cause == context.Canceled {
				ctx, cancel = context.WithCancel(t.Context())
				time.AfterFunc(limit, cancel)
			} else {
				ctx, cancel = context.WithTimeout(t.Context(), limit)
			}
			err := VerifyIdle(ctx, builder)
			cancel()
			if !errors.Is(err, ErrUnverified) || !errors.Is(err, cause) || time.Since(start) != limit {
				t.Fatalf("wait for %v ended after %s with %v", cause, time.Since(start), err)
			}
		}
		start = time.Now()
		err := VerifyIdle(t.Context(), builder)
		if !errors.Is(err, ErrUnverified) || !errors.Is(err, syscall.EWOULDBLOCK) || time.Since(start) != contentionTimeout {
			t.Fatalf("unbounded caller waited %s with %v", time.Since(start), err)
		}
		release()
		start = time.Now()
		if err := VerifyIdle(t.Context(), builder); err != nil || time.Since(start) != 0 {
			t.Fatalf("after release waited %s with %v", time.Since(start), err)
		}
	})
}

func TestAcquireRejectsPathChangeWhileWaiting(t *testing.T) {
	for _, change := range []string{"replacement", "symlink to original", "removed during setup"} {
		t.Run(change, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				builder, _, release := holdLock(t)
				if change == "removed during setup" {
					builder.Identity.Lock = model.FileIdentity{}
				}
				done := make(chan error, 1)
				go func() { done <- VerifyIdle(t.Context(), builder) }()
				synctest.Wait()
				select {
				case err := <-done:
					t.Fatalf("returned before release: %v", err)
				default:
				}

				path := builder.MutationLock
				if err := os.Rename(path, path+".old"); err != nil {
					t.Fatal(err)
				}
				switch change {
				case "replacement":
					if err := os.WriteFile(path, nil, 0o600); err != nil {
						t.Fatal(err)
					}
				case "symlink to original":
					if err := os.Symlink(path+".old", path); err != nil {
						t.Fatal(err)
					}
				}
				release()
				want := errReplaced
				if change == "removed during setup" {
					want = os.ErrNotExist
				}
				if err := <-done; !errors.Is(err, ErrUnverified) || !errors.Is(err, want) {
					t.Fatalf("changed path: %v, want %v", err, want)
				}
				builder.MutationLock = path + ".old"
				if err := VerifyIdle(t.Context(), builder); err != nil {
					t.Fatalf("leaked original lock: %v", err)
				}
			})
		})
	}
}

func BenchmarkAcquireUncontended(b *testing.B) {
	builder, _, release := holdLock(b)
	release()
	ctx := b.Context()
	b.ReportAllocs()
	for b.Loop() {
		if err := VerifyIdle(ctx, builder); err != nil {
			b.Fatal(err)
		}
	}
}
