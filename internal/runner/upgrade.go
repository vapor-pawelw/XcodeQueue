package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// InheritWorkerLockFlag is used only by the detached worker command. The
// inherited lock occupies descriptor 3, the first ExtraFiles descriptor.
const InheritWorkerLockFlag = "--inherit-worker-lock"

const (
	inheritedLockFD  = 3
	inheritedReadyFD = 4
	workerReady      = 1
)

var _ ports.StateUpgrader = (*Runner)(nil)

func (r *Runner) UpgradeState(ctx context.Context, reg model.Registration, write func(context.Context) error) (error, error) {
	spawner, ok := r.deps.Spawner.(interface {
		spawnWithLock(context.Context, model.Registration, *workerLock) error
	})
	if !ok {
		return nil, errors.New("cannot upgrade queue state without a compatible worker handoff")
	}
	dir := reg.Repository.StateDir
	lock, ok, err := acquireLock(ctx, dir, r.opts.LockRetry)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("a queue worker still owns the queue. Pause dispatch, let active jobs finish or cancel them, and wait for the worker to exit before retrying --snapshot")
	}
	defer lock.release()
	st, err := r.deps.OpenStore(dir)
	if err != nil {
		return nil, err
	}
	snap, err := st.Snapshot(ctx)
	if err != nil {
		return nil, err
	}
	if snap.Registration != reg {
		return nil, ports.ErrRegistrationConflict
	}
	if snap.Active != nil || snap.Block != nil || snap.Maintenance != nil {
		return nil, stateUpgradeBusy(ports.ErrStateUpgradeBusy)
	}

	writeErr := write(ctx)
	if errors.Is(writeErr, ports.ErrStateUpgradeBusy) {
		return nil, stateUpgradeBusy(writeErr)
	}
	if writeErr != nil && !errors.Is(writeErr, ports.ErrCommitUncertain) {
		return nil, writeErr
	}
	// The child inherits the open file description, so no worker can
	// acquire the lock between state replacement and compatible startup.
	// Attempt handoff even if the submitting context ended after the write.
	startCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), r.opts.ActivateTimeout)
	defer cancel()
	activationErr := spawner.spawnWithLock(startCtx, reg, lock)
	return activationErr, writeErr
}

func stateUpgradeBusy(err error) error {
	return fmt.Errorf("%w. Let live maintenance finish. For an orphaned lease or block, run xq recover with the upgraded binary before retrying --snapshot", err)
}

// ServeInherited adopts the actual worker lock handed to this executable by
// the upgrading process. Validate the descriptor before touching queue state.
func (r *Runner) ServeInherited(ctx context.Context, stateDir string) error {
	ready := os.NewFile(inheritedReadyFD, "worker readiness")
	syscall.CloseOnExec(inheritedReadyFD)
	defer ready.Close()
	path := WorkerLockPath(stateDir)
	f := os.NewFile(inheritedLockFD, path)
	syscall.CloseOnExec(inheritedLockFD)
	lock := &workerLock{f: f}
	info, err := f.Stat()
	if err != nil {
		lock.release()
		return fmt.Errorf("stat inherited worker lock: %w", err)
	}
	expected, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(info, expected) {
		lock.release()
		return fmt.Errorf("inherited descriptor does not name worker lock %s", path)
	}
	if err := flockWorker(f); err != nil {
		lock.release()
		return fmt.Errorf("adopt inherited worker lock %s: %w", path, err)
	}
	return r.serve(ctx, stateDir, lock, ready)
}
