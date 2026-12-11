package runner

import (
	"context"
	"os"
	"syscall"
	"testing"

	"xcodequeue/internal/model"
)

type lockHandoffSpawner struct {
	start func(*workerLock) error
}

func (s lockHandoffSpawner) Spawn(context.Context, model.Registration) (<-chan error, error) {
	panic("state upgrade must hand off its worker lock")
}

func (s lockHandoffSpawner) spawnWithLock(_ context.Context, _ model.Registration, lock *workerLock) error {
	return s.start(lock)
}

func TestStateUpgradeHoldsActualWorkerLockThroughSpawn(t *testing.T) {
	h := newHarness(t)
	assertLocked := func() {
		t.Helper()
		lock, acquired, err := tryLock(h.dir)
		lock.release()
		if err != nil || acquired {
			t.Fatalf("another worker could acquire the lock: acquired=%t, err=%v", acquired, err)
		}
	}
	var inherited *os.File
	defer func() {
		if inherited != nil {
			inherited.Close()
		}
	}()
	written := false
	h.r.deps.Spawner = lockHandoffSpawner{start: func(lock *workerLock) error {
		if !written {
			t.Fatal("handoff started before the state write")
		}
		assertLocked()
		fd, err := syscall.Dup(int(lock.f.Fd()))
		if err != nil {
			return err
		}
		inherited = os.NewFile(uintptr(fd), "worker child")
		return nil
	}}
	activationErr, writeErr := h.r.UpgradeState(t.Context(), h.reg, func(context.Context) error {
		assertLocked()
		written = true
		return nil
	})
	if activationErr != nil || writeErr != nil || inherited == nil {
		t.Fatalf("state upgrade: %v, %v, inherited=%v", activationErr, writeErr, inherited)
	}
	assertLocked()
	inherited.Close()
	inherited = nil
	if held, err := lockHeld(h.dir); err != nil || held {
		t.Fatalf("closing the inherited reference did not release ownership: held=%t, err=%v", held, err)
	}
}
