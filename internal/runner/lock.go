package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	workerLockName   = "worker.lock"
	workerPIDName    = "worker.pid"
	recoveryLockName = "recovery.lock"
	startupLockName  = "worker-startup.lock"
)

// WorkerPIDPath returns an informational file naming the PID of the worker
// that holds the lock. Ownership is decided only by the lock; the file can be
// stale after a crash and is for diagnostics and test fixtures.
func WorkerPIDPath(stateDir string) string { return filepath.Join(stateDir, workerPIDName) }

func writeWorkerPID(stateDir string) {
	path := WorkerPIDPath(stateDir)
	tmp := path + ".tmp"
	if os.WriteFile(tmp, []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600) == nil {
		_ = os.Rename(tmp, path)
	}
}

func removeWorkerPID(stateDir string) {
	path := WorkerPIDPath(stateDir)
	if data, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(data)) == strconv.Itoa(os.Getpid()) {
		_ = os.Remove(path)
	}
}

// WorkerLockPath returns the lock file that identifies the live worker.
func WorkerLockPath(stateDir string) string { return filepath.Join(stateDir, workerLockName) }

// workerLock is an exclusive flock on the worker lock file. Go opens files
// close-on-exec, so launched build children never inherit the lock.
type workerLock struct{ f *os.File }

func (l *workerLock) release() {
	if l != nil && l.f != nil {
		_ = l.f.Close()
		l.f = nil
	}
}

// tryLock attempts the worker lock once without waiting.
func tryLock(stateDir string) (*workerLock, bool, error) {
	return tryNamedLock(stateDir, workerLockName)
}

func tryNamedLock(stateDir, name string) (*workerLock, bool, error) {
	return tryOpenLock(stateDir, name, os.O_RDWR|os.O_CREATE)
}

// A diagnostic can coordinate with an existing worker without creating
// any files, even when an older installation has no startup lock.
func tryOpenLock(stateDir, name string, flags int) (*workerLock, bool, error) {
	if !filepath.IsAbs(stateDir) {
		return nil, false, fmt.Errorf("state directory %q is not absolute", stateDir)
	}
	path := filepath.Join(stateDir, name)
	f, err := os.OpenFile(path, flags|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, false, fmt.Errorf("open worker lock %s: %w", path, err)
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		if err == nil {
			err = errors.New("not a regular file")
		}
		return nil, false, fmt.Errorf("worker lock %s: %w", path, err)
	}
	err = flockWorker(f)
	switch {
	case err == nil:
		return &workerLock{f: f}, true, nil
	case errors.Is(err, syscall.EWOULDBLOCK):
		f.Close()
		return nil, false, nil
	default:
		f.Close()
		return nil, false, fmt.Errorf("lock %s: %w", path, err)
	}
}

func flockWorker(f *os.File) error {
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// acquireLock retries tryLock for up to wait. It returns false without an
// error when another process held the lock for the whole period.
func acquireLock(ctx context.Context, stateDir string, wait time.Duration) (*workerLock, bool, error) {
	return acquireNamedLock(ctx, stateDir, workerLockName, wait)
}

func acquireNamedLock(ctx context.Context, stateDir, name string, wait time.Duration) (*workerLock, bool, error) {
	deadline := time.Now().Add(wait)
	delay := time.Millisecond
	for {
		lock, ok, err := tryNamedLock(stateDir, name)
		if err != nil || ok {
			return lock, ok, err
		}
		if !time.Now().Before(deadline) {
			return nil, false, nil
		}
		if err := sleep(ctx, delay); err != nil {
			return nil, false, err
		}
		if delay *= 2; delay > 20*time.Millisecond {
			delay = 20 * time.Millisecond
		}
	}
}

// lockHeld probes whether a worker holds the lock. The probe holds the lock
// only momentarily, which a starting worker tolerates by retrying.
func lockHeld(stateDir string) (bool, error) {
	lock, ok, err := tryLock(stateDir)
	if err != nil {
		return false, err
	}
	lock.release()
	return !ok, nil
}

func recoveryRequested(dir string) (bool, error) {
	lock, available, err := tryNamedLock(dir, recoveryLockName)
	lock.release()
	return !available, err
}

// requestWorkerLock asks a polling worker to yield between jobs. Only the
// worker lock grants ownership. Drop the request before starting a replacement
// so the replacement won't immediately yield to its own caller. Even a failed
// request can make a worker exit, so the caller must recheck for pending work.
func requestWorkerLock(ctx context.Context, dir string, wait time.Duration) (*workerLock, bool, error) {
	deadline := time.Now().Add(wait)
	request, ok, err := acquireNamedLock(ctx, dir, recoveryLockName, wait)
	if !ok || err != nil {
		return nil, false, err
	}
	defer request.release()
	return acquireLock(ctx, dir, time.Until(deadline))
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
