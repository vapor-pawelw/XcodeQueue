package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"xcodequeue/internal/ports"
)

const (
	stateFileName = "state.json"
	lockFileName  = "state.lock"
	tempPrefix    = stateFileName + ".tmp-"
	tempPattern   = tempPrefix + "*"

	lockExclusive = syscall.LOCK_EX
	lockShared    = syscall.LOCK_SH

	maxLockPoll = 10 * time.Millisecond
	maxStateLen = 64 << 20 // The same byte limit applies to reads and writes.
)

// fileLock is an advisory flock(2) lock on the dedicated lock file. The lock
// file is never replaced, so its inode stays stable across state writes and
// every process contends on the same inode. The kernel releases the lock when
// the descriptor is closed, including after a crash.
type fileLock struct {
	f *os.File
}

// acquireLock opens the lock file without following symlinks and takes the
// requested flock mode, polling so that a context can bound the wait. A missing
// state directory reports ErrStateMissing.
func (s *Store) acquireLock(ctx context.Context, how int) (*fileLock, error) {
	return s.acquireFileLock(ctx, s.LockPath(), how)
}

func (s *Store) acquireFileLock(ctx context.Context, path string, how int) (*fileLock, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: state directory %s does not exist; run xq init", ports.ErrStateMissing, s.dir)
		}
		if errors.Is(err, syscall.ELOOP) {
			return nil, &StateError{Path: path, Reason: "the lock file is a symbolic link", Hint: corruptHint}
		}
		return nil, fmt.Errorf("open queue lock %s: %w", path, err)
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("stat queue lock %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, &StateError{Path: path, Reason: "the lock file is not a regular file", Hint: corruptHint}
	}

	fd := int(f.Fd())
	delay := 250 * time.Microsecond
	for {
		err := syscall.Flock(fd, how|syscall.LOCK_NB)
		if err == nil {
			return &fileLock{f: f}, nil
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) || how&syscall.LOCK_NB != 0 {
			f.Close()
			return nil, fmt.Errorf("lock queue state %s: %w", path, err)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			f.Close()
			return nil, fmt.Errorf("wait for queue lock %s: %w", path, ctx.Err())
		case <-timer.C:
		}
		if delay *= 2; delay > maxLockPoll {
			delay = maxLockPoll
		}
	}
}

func (l *fileLock) release() {
	// Closing the descriptor releases the flock.
	_ = l.f.Close()
}

// Mutations keep their exclusive lock from before this read through commit.
func (s *Store) readState() (*state, error) {
	f, err := s.openState()
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return f.read()
}

type stateFile struct {
	*os.File
	size int
}

// openSnapshot pins a committed revision under the shared lock. Writers
// replace files atomically, so the open descriptor remains a consistent
// snapshot. Releasing the lock before decoding prevents a fast poller from
// starving writers when decoding takes longer than the polling interval.
func (s *Store) openSnapshot(ctx context.Context) (*stateFile, error) {
	lock, err := s.acquireLock(ctx, lockShared)
	if err != nil {
		return nil, err
	}
	defer lock.release()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.openState()
}

func (s *Store) openState() (*stateFile, error) {
	path := s.StatePath()
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s; run xq init", ports.ErrStateMissing, path)
		}
		if errors.Is(err, syscall.ELOOP) {
			return nil, &StateError{Path: path, Reason: "the state file is a symbolic link", Hint: corruptHint}
		}
		return nil, fmt.Errorf("open queue state %s: %w", path, err)
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("stat queue state %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, &StateError{Path: path, Reason: "the state file is not a regular file", Hint: corruptHint}
	}
	if info.Size() > maxStateLen {
		f.Close()
		return nil, &StateError{Path: path, Reason: "the state file exceeds the supported size", Hint: corruptHint}
	}
	return &stateFile{File: f, size: int(info.Size())}, nil
}

func (f *stateFile) read() (*state, error) {
	path := f.Name()
	// Allocate once at the checked size. One extra byte detects growth
	// instead of silently accepting a valid prefix of a modified file.
	data := make([]byte, f.size+1)
	n, err := f.ReadAt(data, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("read queue state %s: %w", path, err)
	}
	if n != f.size {
		return nil, &StateError{Path: path, Reason: "the state file changed size during the read", Hint: corruptHint}
	}
	st, err := decodeState(data[:n])
	if err != nil {
		var se *StateError
		if errors.As(err, &se) {
			se.Path = path
		}
		return nil, err
	}
	return st, nil
}

// writeState durably replaces the state file. It writes and syncs a private
// temporary file in the same directory, renames it over the state file and
// syncs the directory. A failure before the rename leaves the previous state
// intact and returns an ordinary error. A failure after the rename wraps
// ports.ErrCommitUncertain because the new state may or may not survive.
// The caller must hold the exclusive lock.
func (s *Store) writeState(st *state) error {
	data, err := encodeState(st)
	if err != nil {
		return fmt.Errorf("encode queue state: %w", err)
	}
	s.removeStaleTemps()

	if err := s.replaceFile(s.StatePath(), data, func() error {
		if s.hooks.beforeReplace != nil {
			if err := s.hooks.beforeReplace(); err != nil {
				return err
			}
		}
		if st.admitting() {
			if len(st.snap.Jobs) == 0 || st.snap.Jobs[len(st.snap.Jobs)-1].Sequence != st.nextSequence-1 {
				return errors.New("missing admitted job")
			}
			if err := s.saveJobLabels(&st.snap.Jobs[len(st.snap.Jobs)-1]); err != nil {
				return fmt.Errorf("save job labels: %w. Check the label file or submit without display options", err)
			}
		}
		return nil
	}); err != nil {
		return fmt.Errorf("replace queue state: %w", err)
	}
	if err := s.syncDir(); err != nil {
		return fmt.Errorf("%w: sync state directory %s: %v", ports.ErrCommitUncertain, s.dir, err)
	}
	return nil
}

// replaceFile stages a private file in the queue directory. The caller
// syncs the directory once after publishing all files for the transaction.
func (s *Store) replaceFile(path string, data []byte, beforeReplace func() error) error {
	tmp, err := os.CreateTemp(s.dir, tempPattern) // Mode 0600.
	if err != nil {
		return fmt.Errorf("create temporary queue state: %w", err)
	}
	tmpPath := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write temporary queue state: %w", err)
	}
	// On Darwin, File.Sync issues F_FULLFSYNC.
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("sync temporary queue state: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temporary queue state: %w", err)
	}
	if beforeReplace != nil {
		if err := beforeReplace(); err != nil {
			return err
		}
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	committed = true
	return nil
}

func (s *Store) syncDir() error {
	if s.hooks.afterReplace != nil {
		if err := s.hooks.afterReplace(); err != nil {
			return err
		}
	}
	d, err := os.Open(s.dir)
	if err != nil {
		return err
	}
	defer d.Close()
	for {
		err := syscall.Fsync(int(d.Fd()))
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// removeStaleTemps deletes temporary files left by an interrupted writer.
// Only the exclusive lock holder writes, so none of them can be in use.
func (s *Store) removeStaleTemps() {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), tempPrefix) && e.Type().IsRegular() {
			_ = os.Remove(filepath.Join(s.dir, e.Name()))
		}
	}
}
