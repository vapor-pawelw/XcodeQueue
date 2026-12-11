// Package checkoutlock guards worktree mutation through worker crashes.
package checkoutlock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"

	"xcodequeue/internal/fileid"
	"xcodequeue/internal/model"
)

var ErrUnverified = errors.New("checkout mutation could not be ruled out")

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
		err = errors.New("the registered checkout lock was replaced")
	}
	if err == nil {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	}
	if err != nil {
		f.Close()
		return ctx, nil, lockError(builder, err)
	}
	l := heldLock{file: f, path: builder.MutationLock, identity: identity}
	return context.WithValue(ctx, mutationLockKey{}, l), func() { f.Close() }, nil
}

func lockError(builder model.Builder, err error) error {
	return fmt.Errorf("%w in %q: %v", ErrUnverified, builder.Path, err)
}

// Identity returns the file identity of the lock held for this operation.
func Identity(ctx context.Context, builder model.Builder) model.FileIdentity {
	if lock, ok := ctx.Value(mutationLockKey{}).(heldLock); ok && lock.path == builder.MutationLock {
		return lock.identity
	}
	return model.FileIdentity{}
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
		return lockError(builder, errors.New("the registered checkout lock was replaced"))
	}
	return nil
}
