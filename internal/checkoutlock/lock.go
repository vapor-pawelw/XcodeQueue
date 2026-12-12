// Package checkoutlock guards worktree mutation through worker crashes.
package checkoutlock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"

	"xcodequeue/internal/fileid"
	"xcodequeue/internal/model"
)

var (
	ErrUnverified = errors.New("checkout mutation could not be ruled out")
	errReplaced   = errors.New("the registered checkout lock was replaced")
)

const contentionTimeout = 250 * time.Millisecond

type mutationLockKey struct{}

type heldLock struct {
	file     *os.File
	path     string
	identity model.FileIdentity
}

// Acquire verifies the lock inode before taking ownership. Git inherits the
// flock's open file description, so closing the worker descriptor preserves
// the lock for as long as a Git child still owns it.
func Acquire(ctx context.Context, builder model.Builder) (context.Context, func(), error) {
	if builder.MutationLock == "" {
		return ctx, func() {}, nil
	}
	if err := ctx.Err(); err != nil {
		return ctx, nil, lockError(builder, err)
	}
	flags := os.O_RDWR | syscall.O_NOFOLLOW | syscall.O_NONBLOCK
	if builder.Identity.Lock.Inode == 0 {
		flags |= os.O_CREATE
	}
	f, err := os.OpenFile(builder.MutationLock, flags, 0o600)
	if err != nil {
		return ctx, nil, lockError(builder, err)
	}
	info, err := f.Stat()
	var identity model.FileIdentity
	if err == nil {
		identity, err = fileid.Of(info)
		if !info.Mode().IsRegular() {
			err = errors.New("expected a regular checkout lock file")
		}
	}
	if err == nil && builder.Identity.Lock.Inode != 0 && identity != builder.Identity.Lock {
		err = errReplaced
	}
	if err == nil {
		err = acquireFlock(ctx, f, info)
	}
	if err != nil {
		f.Close()
		return ctx, nil, lockError(builder, err)
	}
	l := heldLock{file: f, path: builder.MutationLock, identity: identity}
	return context.WithValue(ctx, mutationLockKey{}, l), func() { f.Close() }, nil
}

// A concurrent fork can briefly retain this descriptor until exec. Give it
// time to close, but never drop a surviving Git child's inherited lock.
func acquireFlock(ctx context.Context, f *os.File, opened os.FileInfo) error {
	const flags = syscall.LOCK_EX | syscall.LOCK_NB
	fd := int(f.Fd())
	if err := syscall.Flock(fd, flags); !errors.Is(err, syscall.EWOULDBLOCK) {
		return err
	}

	deadline := time.Now().Add(contentionTimeout)
	for delay := time.Millisecond; ; delay = min(2*delay, 10*time.Millisecond) {
		select {
		case <-ctx.Done():
		case <-time.After(min(delay, time.Until(deadline))):
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !time.Now().Before(deadline) {
			return syscall.EWOULDBLOCK
		}
		err := syscall.Flock(fd, flags)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return err
		}
	}

	// Check the held descriptor and the directory entry against the original
	// inode, even during setup before its identity is registered.
	held, err := f.Stat()
	if err != nil {
		return err
	}
	current, err := os.Lstat(f.Name())
	if err != nil {
		return err
	}
	if !os.SameFile(opened, held) || !current.Mode().IsRegular() || !os.SameFile(held, current) {
		return errReplaced
	}
	return ctx.Err()
}

func lockError(builder model.Builder, err error) error {
	return fmt.Errorf("%w in %q: %w", ErrUnverified, builder.Path, err)
}

// Identity returns the file identity of the lock held for this operation.
func Identity(ctx context.Context, builder model.Builder) model.FileIdentity {
	if lock, ok := ctx.Value(mutationLockKey{}).(heldLock); ok && lock.path == builder.MutationLock {
		return lock.identity
	}
	return model.FileIdentity{}
}

// CheckHeld verifies that the caller still owns the registered lock and that
// its path still names that file. A context can outlive Acquire's release.
func CheckHeld(ctx context.Context, builder model.Builder) error {
	if builder.MutationLock == "" && builder.Identity == (model.WorktreeIdentity{}) {
		return nil
	}
	lock, ok := ctx.Value(mutationLockKey{}).(heldLock)
	if !ok || lock.path != builder.MutationLock || lock.identity != builder.Identity.Lock {
		return lockError(builder, errors.New("registered checkout lock is not held"))
	}
	if _, err := lock.file.Stat(); err != nil {
		return lockError(builder, err)
	}
	return CheckIdentity(builder)
}

// VerifyIdle proves there is no surviving owner of the recorded lock.
func VerifyIdle(ctx context.Context, builder model.Builder) error {
	_, release, err := Acquire(ctx, builder)
	if err == nil {
		release()
	}
	return err
}

func Inherit(ctx context.Context, cmd *exec.Cmd) {
	if lock, ok := ctx.Value(mutationLockKey{}).(heldLock); ok {
		cmd.ExtraFiles = append(cmd.ExtraFiles, lock.file)
	}
}

// CheckIdentity is a read-only diagnostic that does not contend with Git.
func CheckIdentity(builder model.Builder) error {
	info, err := os.Lstat(builder.MutationLock)
	if err != nil {
		return lockError(builder, err)
	}
	id, err := fileid.Of(info)
	if err != nil {
		return lockError(builder, err)
	}
	if !info.Mode().IsRegular() || id != builder.Identity.Lock {
		return lockError(builder, errReplaced)
	}
	return nil
}
