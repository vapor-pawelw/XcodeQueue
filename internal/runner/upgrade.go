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
	spawnWithLock(context.Context, model.Registration, *workerLock, *workerLock, func(context.Context) error) error
}

func (r *Runner) waitForStartup(ctx context.Context, dir string) (*workerLock, error) {
	startup, ok, err := acquireNamedLock(ctx, dir, startupLockName, r.opts.ActivateTimeout)
	if err != nil {
		return nil, fmt.Errorf("wait for worker startup in %s: %w", dir, err)
	}
	if !ok {
		return nil, fmt.Errorf("worker startup is still in progress; check xq status and %s before retrying", WorkerLogPath(dir))
	}
	return startup, nil
}

// waitForUpgrade runs only after a yielding worker releases worker.lock.
// A slow submitter can still commit and disappear after a client's startup
// timeout. Keep the post-release recheck pending until startup settles or
// the worker shuts down. Lock errors fall through to the normal recheck.
func (r *Runner) waitForUpgrade(ctx context.Context, dir string) {
	for ctx.Err() == nil {
		startup, ok, err := acquireNamedLock(ctx, dir, startupLockName, r.opts.ActivateTimeout)
		startup.release()
		if ok || err != nil {
			return
		}
	}
}

func (r *Runner) startWorker(ctx context.Context, spawner handoffSpawner, reg model.Registration, lock, startup *workerLock, onReady func(context.Context) error) error {
	startCtx, cancel := context.WithTimeout(ctx, r.opts.ActivateTimeout)
	defer cancel()
	return spawner.spawnWithLock(startCtx, reg, lock, startup, onReady)
}

func (r *Runner) lockForUpgrade(ctx context.Context, dir string) (*workerLock, error) {
	lock, ok, err := requestWorkerLock(ctx, dir, r.opts.LockRetry)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("a queue worker still owns the queue. Pause dispatch, let active jobs finish or cancel them, and wait for the worker to exit before retrying --snapshot")
	}
	return lock, nil
}

func upgradeSnapshot(ctx context.Context, st ports.Store, reg model.Registration) (model.QueueSnapshot, error) {
	snap, err := st.Snapshot(ctx)
	if err == nil && snap.Registration != reg {
		return model.QueueSnapshot{}, ports.ErrRegistrationConflict
	}
	return snap, err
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
	rearm := false
	defer func() {
		startup.release()
		if rearm {
			// The worker could have died with a lease while we waited.
			// A refusal cannot authorize recovery of that orphan.
			err := r.activatePending(ctx, st, reg, func(s model.QueueSnapshot) bool {
				return !hasActiveLease(s) && needsWorker(s)
			})
			if err != nil {
				r.opts.Logf("reactivate queue worker: %v", err)
			}
		}
	}()
	snap, err := upgradeSnapshot(ctx, st, reg)
	if err != nil {
		return nil, err
	}
	// Another submitter may have completed the first admission while this
	// one captured its source or waited for startup. In that case Enqueue
	// handles ordinary admission and request-ID replay, even on a busy v3 queue.
	var lock *workerLock
	w := worker{r: r, store: st, stateDir: dir, reg: reg}
	if !snap.HasSnapshots() {
		// Only asking a live owner to yield can displace a deadline
		// worker. A refused admission must not recover an existing orphan.
		var available bool
		lock, available, err = tryLock(dir)
		if err != nil {
			return nil, err
		}
		if !available {
			rearm = true
			lock, err = r.lockForUpgrade(ctx, dir)
			if err != nil {
				return nil, err
			}
		}
		defer lock.release()
		// The old worker could have changed the lease before yielding.
		snap, err = upgradeSnapshot(ctx, st, reg)
		if err != nil {
			return nil, err
		}
		if !snap.CanUpgradeState() {
			return nil, stateUpgradeBusy(ports.ErrStateUpgradeBusy)
		}
		// Expire waiting jobs while this owner handles the handoff.
		defer w.pollWaiting(ctx)()
	}

	writeErr := write(ctx)
	if errors.Is(writeErr, ports.ErrStateUpgradeBusy) {
		return nil, stateUpgradeBusy(writeErr)
	}
	if writeErr != nil && !errors.Is(writeErr, ports.ErrCommitUncertain) {
		return nil, writeErr
	}
	if lock == nil {
		// As in Activate, probe only after admission. The previous starter
		// may have failed, or its worker may already have exited.
		var available bool
		lock, available, err = tryLock(dir)
		if err != nil || !available {
			return err, writeErr
		}
		defer lock.release()
		defer w.pollWaiting(ctx)()
	}
	// The child inherits both descriptions, so the queue stays reserved and
	// reports startup in progress until the handoff is committed or aborted.
	rearm = false
	activationErr := r.startWorker(context.WithoutCancel(ctx), spawner, reg, lock, startup, nil)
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
