package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"xcodequeue/internal/ports"
)

func TestProbeReservationRequiresExistingLocksAndCurrentBlock(t *testing.T) {
	h := newHarness(t)
	h.r.deps.OpenStore = func(string) (ports.Store, error) { return h.store, nil }
	reserve := func(want string) {
		t.Helper()
		if release, reason := h.r.reserveBazelProbe(t.Context(), h.reg, "former", "obsolete"); release != nil || reason != want {
			t.Fatalf("reservation with no current block: locked=%t reason=%q", release != nil, reason)
		}
	}
	for _, name := range []string{startupLockName, workerLockName} {
		reserve("coordination_unavailable")
		if _, err := os.Lstat(filepath.Join(h.dir, name)); !os.IsNotExist(err) {
			t.Fatalf("probe created %s: %v", name, err)
		}
		lock, ok, err := tryNamedLock(h.dir, name)
		if err != nil || !ok {
			t.Fatal("reserve", name, err)
		}
		lock.release()
	}
	// Force activation at the exact moment the probe reads the queue.
	// It must wait on startup instead of mistaking the probe for a worker.
	h.r.deps.OpenStore = func(string) (ports.Store, error) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := h.r.activate(ctx, h.reg); !errors.Is(err, context.Canceled) {
			t.Fatalf("activation during diagnostic: %v", err)
		}
		return h.store, nil
	}
	reserve("block_changed")
	for _, name := range []string{startupLockName, workerLockName} {
		lock, ok, err := tryNamedLock(h.dir, name)
		if !ok || err != nil {
			t.Fatalf("probe left %s held: %v", name, err)
		}
		lock.release()
	}
	if h.spawns.Load() != 0 {
		t.Fatal("diagnosis activated a worker")
	}
}
