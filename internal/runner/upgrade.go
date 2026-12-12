package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// InheritWorkerLockFlag is used only by the detached worker command. The
// inherited lock occupies descriptor 3, the first ExtraFiles descriptor.
const InheritWorkerLockFlag = "--inherit-worker-lock"

const (
	inheritedLockFD    = 3
	inheritedReadyFD   = 4
	inheritedPermitFD  = 5
	inheritedStartupFD = 6
	workerReady        = 1
	workerPermit       = 1
)

var _ ports.StateUpgrader = (*Runner)(nil)

type handoffSpawner interface {
	spawnWithLock(context.Context, model.Registration, *workerLock, *workerLock) error
}

func (r *Runner) waitForStartup(ctx context.Context, dir string) (*workerLock, error) {
	startup, ok, err := acquireNamedLock(ctx, dir, startupLockName, r.opts.ActivateTimeout)
	if err != nil {
		return nil, fmt.Errorf("wait for worker startup in %s: %w", dir, err)
	}
	if !ok {
		return nil, fmt.Errorf("worker startup is still in progress; see %s and retry xq resume", WorkerLogPath(dir))
	}
	return startup, nil
}

func (r *Runner) startWorker(ctx context.Context, spawner handoffSpawner, reg model.Registration, lock, startup *workerLock) error {
	startCtx, cancel := context.WithTimeout(ctx, r.opts.ActivateTimeout)
	defer cancel()
	return spawner.spawnWithLock(startCtx, reg, lock, startup)
}

func (r *Runner) UpgradeState(ctx context.Context, reg model.Registration, write func(context.Context) error) (error, error) {
	spawner, ok := r.deps.Spawner.(handoffSpawner)
	if !ok {
		return nil, errors.New("cannot upgrade queue state without a compatible worker handoff")
	}
	dir := reg.Repository.StateDir
	st, err := r.deps.OpenStore(dir)
	if err != nil {
		return nil, err
	}
	// Announce startup before the state write becomes visible to other clients.
	startup, err := r.waitForStartup(ctx, dir)
	if err != nil {
		return nil, err
	}
	handoff := false
	defer func() {
		startup.release()
		if !handoff {
			// A refused upgrade can still have displaced a deadline worker.
			// Activate takes the startup lock itself.
			r.activateIfNeeded(ctx, st, reg)
		}
	}()
	lock, ok, err := requestWorkerLock(ctx, dir, r.opts.LockRetry)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("a queue worker still owns the queue. Pause dispatch, let active jobs finish or cancel them, and wait for the worker to exit before retrying --snapshot")
	}
	defer lock.release()
	snap, err := st.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	if snap.Registration != reg {
		return nil, ports.ErrRegistrationConflict
	}
	if !snap.CanUpgradeState() {
		return nil, stateUpgradeBusy(ports.ErrStateUpgradeBusy)
	}

	// Until the child acknowledges startup the upgrader owns polling.
	// Expiry cannot claim work or run recovery ahead of the grant.
	w := worker{r: r, store: st, stateDir: dir, reg: reg}
	defer w.pollWaiting(ctx)()
	writeErr := write(ctx)
	if errors.Is(writeErr, ports.ErrStateUpgradeBusy) {
		return nil, stateUpgradeBusy(writeErr)
	}
	if writeErr != nil && !errors.Is(writeErr, ports.ErrCommitUncertain) {
		return nil, writeErr
	}
	// The child inherits both descriptions, so the queue stays reserved and
	// reports startup in progress until the handoff is committed or aborted.
	handoff = true
	activationErr := r.startWorker(context.WithoutCancel(ctx), spawner, reg, lock, startup)
	return activationErr, writeErr
}

func stateUpgradeBusy(err error) error {
	return fmt.Errorf("%w. Let live maintenance finish. For an orphaned lease or block, run xq recover with the upgraded binary before retrying --snapshot", err)
}

// ServeInherited adopts the actual worker and startup locks before touching
// queue state. It waits for permission to dispatch after validating the queue.
func (r *Runner) ServeInherited(ctx context.Context, stateDir string) error {
	ready := os.NewFile(inheritedReadyFD, "worker readiness")
	syscall.CloseOnExec(inheritedReadyFD)
	defer ready.Close()
	permit := os.NewFile(inheritedPermitFD, "worker dispatch permission")
	syscall.CloseOnExec(inheritedPermitFD)
	defer permit.Close()
	startup, err := adoptLock(inheritedStartupFD, filepath.Join(stateDir, startupLockName))
	if err != nil {
		return err
	}
	defer startup.release()
	lock, err := adoptLock(inheritedLockFD, WorkerLockPath(stateDir))
	if err != nil {
		return err
	}
	return r.serve(ctx, stateDir, lock, func() error {
		if _, err := ready.Write([]byte{workerReady}); err != nil {
			return fmt.Errorf("acknowledge worker startup: %w", err)
		}
		_ = ready.Close()
		var grant [1]byte
		if _, err := io.ReadFull(permit, grant[:]); err != nil {
			return fmt.Errorf("wait for worker startup permission: %w", err)
		}
		if grant[0] != workerPermit {
			return errors.New("invalid worker startup permission")
		}
		_ = permit.Close()
		startup.release()
		return nil
	})
}

func adoptLock(fd uintptr, path string) (*workerLock, error) {
	f := os.NewFile(fd, path)
	syscall.CloseOnExec(int(fd))
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("stat inherited lock %s: %w", path, err)
	}
	expected, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(info, expected) {
		f.Close()
		return nil, fmt.Errorf("inherited descriptor does not name lock %s", path)
	}
	if err := flockWorker(f); err != nil {
		f.Close()
		return nil, fmt.Errorf("adopt inherited lock %s: %w", path, err)
	}
	return &workerLock{f: f}, nil
}
