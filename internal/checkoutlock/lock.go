// Package checkoutlock guards worktree mutation through worker crashes.
package checkoutlock

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"syscall"

	"xcodequeue/internal/model"
)

type mutationLockKey struct{}

// Git inherits the flock's open file description. If the worker dies during
// checkout, reacquiring the slot lock only succeeds once Git also releases
// it. Close our descriptor without explicitly unlocking it.
func Acquire(ctx context.Context, builder model.Builder) (context.Context, func(), error) {
	if builder.MutationLock == "" {
		return ctx, func() {}, nil
	}
	f, err := os.OpenFile(builder.MutationLock, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return ctx, nil, fmt.Errorf("open checkout lock: %w", err)
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = fmt.Errorf("expected a regular checkout lock file")
	}
	if err == nil {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	}
	if err != nil {
		f.Close()
		return ctx, nil, fmt.Errorf("cannot verify that Git is idle in %q: %w", builder.Path, err)
	}
	return context.WithValue(ctx, mutationLockKey{}, f), func() { f.Close() }, nil
}

// Inherit keeps the checkout lock held until the Git child closes its fd.
func Inherit(ctx context.Context, cmd *exec.Cmd) {
	if lock, ok := ctx.Value(mutationLockKey{}).(*os.File); ok {
		cmd.ExtraFiles = append(cmd.ExtraFiles, lock)
	}
}
