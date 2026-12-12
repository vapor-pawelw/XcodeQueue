package checkoutlock

import (
	"errors"
	"os"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"xcodequeue/internal/model"
)

func TestProbeIdleIsReadOnlyAndNonblocking(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b, _, release := holdLock(t)
		legacy := b
		legacy.Identity = model.WorktreeIdentity{}
		start := time.Now()
		for _, builder := range []model.Builder{b, legacy} {
			err := ProbeIdle(builder)
			if !errors.Is(err, ErrUnverified) || !errors.Is(err, syscall.EWOULDBLOCK) || time.Since(start) != 0 {
				t.Fatalf("held lock took %s and returned %v", time.Since(start), err)
			}
		}
		release()
		if err := os.Chmod(b.MutationLock, 0o400); err != nil {
			t.Fatal(err)
		}
		reader, err := os.Open(b.MutationLock)
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		if err := syscall.Flock(int(reader.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
			t.Fatal(err)
		}
		if err := ProbeIdle(b); err != nil {
			t.Fatalf("concurrent read-only probes conflicted: %v", err)
		}
	})
}

func TestProbeIdleRequiresOriginalLock(t *testing.T) {
	b, _, release := holdLock(t)
	release()
	path := b.MutationLock
	if err := os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := ProbeIdle(b); !errors.Is(err, ErrUnverified) || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing registered lock: %v", err)
	}
	legacy := b
	legacy.Identity = model.WorktreeIdentity{}
	if err := ProbeIdle(legacy); err != nil {
		t.Fatalf("missing legacy lock: %v", err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("probe created a missing lock: %v", err)
	}
	if err := os.Symlink(path+".saved", path); err != nil {
		t.Fatal(err)
	}
	if err := ProbeIdle(b); !errors.Is(err, ErrUnverified) {
		t.Fatalf("symlink to original lock: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ProbeIdle(b); !errors.Is(err, errReplaced) {
		t.Fatalf("replacement lock: %v", err)
	}
}
