package process

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"syscall"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// The launch record <JobID>.launch closes the window between launching a
// child and the runner journaling its identity.
//
// Start creates it exclusively after the log and before launch, and takes an
// exclusive flock on a read-only open file description that the child
// inherits as file descriptor 3. flock locks belong to the open file
// description, so the lock stays held while the child (or a descendant that
// kept the descriptor) lives, even after the worker dies. As soon as the
// child's identity is known Start writes it into the record, syncs it and
// only then releases the lock. A worker killed anywhere in between leaves
// either a complete identity or a record whose lock the job still holds,
// unless the job itself closed descriptor 3 first, which the process scan in
// Inspect then covers.

const launchSuffix = ".launch"

func launchPath(loc ports.LogLocation) (string, error) {
	path, err := LogPath(loc)
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(path, ".log") + launchSuffix, nil
}

// launchRecord is the worker side of a launch record during Start.
type launchRecord struct {
	file *os.File // Write-only, for the identity.
	lock *os.File // Read-only, flocked and inherited by the child.
}

func createLaunchRecord(loc ports.LogLocation) (*launchRecord, error) {
	path, err := launchPath(loc)
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create launch record: %w", err)
	}
	lock, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err == nil {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err != nil {
			lock.Close()
		}
	}
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("lock launch record: %w", err)
	}
	return &launchRecord{file: f, lock: lock}, nil
}

// commit durably records identity and releases the lock. On failure the lock
// is left to the child, so a later Inspect still sees the launch as live.
func (r *launchRecord) commit(identity model.ProcessIdentity) error {
	line := fmt.Sprintf("%d %d %s\n", identity.PID, identity.GroupID, identity.StartID)
	_, err := r.file.WriteAt([]byte(line), 0)
	if err == nil {
		err = r.file.Sync()
	}
	if err != nil {
		r.close()
		return fmt.Errorf("record process identity: %w", err)
	}
	err = syscall.Flock(int(r.lock.Fd()), syscall.LOCK_UN)
	r.close()
	if err != nil {
		return fmt.Errorf("release launch lock: %w", err)
	}
	return nil
}

// close drops the worker's descriptors without releasing the lock, which the
// child keeps while it holds descriptor 3.
func (r *launchRecord) close() {
	r.file.Close()
	r.lock.Close()
}

// launchState is what Inspect learns from a launch record.
type launchState struct {
	present  bool
	birth    time.Time
	identity *model.ProcessIdentity // Nil until Start committed it.
	locked   bool                   // A process still holds the launch lock.
}

// A targeted check must agree with the original worker's launch record.
func launchMatches(loc ports.LogLocation, identity model.ProcessIdentity) bool {
	st, err := readLaunchRecord(loc)
	return err == nil && !st.locked && st.identity != nil && *st.identity == identity
}

func readLaunchRecord(loc ports.LogLocation) (launchState, error) {
	path, err := launchPath(loc)
	if err != nil {
		return launchState{}, err
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return launchState{}, nil
	}
	if err != nil {
		return launchState{}, fmt.Errorf("read launch record: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return launchState{}, fmt.Errorf("read launch record: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() > 4<<10 {
		return launchState{}, fmt.Errorf("launch record %s is not a small regular file", path)
	}
	st := launchState{present: true, birth: fileBirth(info)}
	data := make([]byte, info.Size())
	if _, err := f.ReadAt(data, 0); err != nil && info.Size() > 0 {
		return launchState{}, fmt.Errorf("read launch record: %w", err)
	}
	// A torn or missing identity line means the worker died before commit
	// finished; the lock then remains the evidence.
	st.identity = parseLaunchIdentity(string(data))
	switch err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); {
	case err == nil:
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	case errors.Is(err, syscall.EWOULDBLOCK):
		st.locked = true
	default:
		return launchState{}, fmt.Errorf("probe launch lock: %w", err)
	}
	return st, nil
}

func parseLaunchIdentity(data string) *model.ProcessIdentity {
	line, rest, ok := strings.Cut(data, "\n")
	if !ok || rest != "" {
		return nil
	}
	var id model.ProcessIdentity
	if n, err := fmt.Sscanf(line, "%d %d %s", &id.PID, &id.GroupID, &id.StartID); err != nil || n != 3 {
		return nil
	}
	if id.PID <= 0 || id.GroupID <= 0 || fmt.Sprintf("%d %d %s", id.PID, id.GroupID, id.StartID) != line {
		return nil
	}
	if _, err := parseStartID(id.StartID); err != nil {
		return nil
	}
	return &id
}
