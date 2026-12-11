package repository

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"xcodequeue/internal/checkoutlock"
	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

var _ ports.PoolRepository = (*Repository)(nil)

// PreparePool creates the second worktree while the caller owns the setup
// maintenance lease. The marker lets a retry recognize a completed Git add
// even if the worker was interrupted before committing the pool state.
func (r *Repository) PreparePool(ctx context.Context, reg model.Registration) error {
	current, err := r.ReadRegistration(ctx, reg.Repository)
	if err != nil {
		return err
	}
	if current != reg || reg.Builder.Mode != model.BuilderDedicated {
		return fmt.Errorf("%w: a builder pool requires a dedicated registration", ports.ErrRegistrationConflict)
	}
	if err := r.VerifyPoolSlot(ctx, reg, 0); err != nil {
		return err
	}
	second := reg.PoolBuilder(1)
	ctx, release, err := checkoutlock.Acquire(ctx, second)
	if err != nil {
		return err
	}
	defer release()
	marker := filepath.Join(reg.Repository.StateDir, "slot-2.setup")
	info, err := os.Lstat(marker)
	switch {
	case err == nil && info.Mode().IsRegular():
		if _, err := os.Lstat(second.Path); err == nil {
			return r.VerifyPoolSlot(ctx, reg, 1)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return err
	case err == nil:
		return fmt.Errorf("pool setup marker %q must be a regular file", marker)
	}
	if err := createBuilderAt(ctx, reg.Repository, second.Path, func() error {
		f, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if errors.Is(err, os.ErrExist) {
			// A prior attempt committed intent before creating the directory.
			return nil
		}
		if err != nil {
			return err
		}
		if err := errors.Join(f.Sync(), f.Close()); err != nil {
			return err
		}
		dir, err := os.Open(reg.Repository.StateDir)
		if err != nil {
			return err
		}
		defer dir.Close()
		return dir.Sync()
	}); err != nil {
		return fmt.Errorf("prepare builder slot %q: %w", second.Path, err)
	}
	return r.VerifyPoolSlot(ctx, reg, 1)
}

func (r *Repository) VerifyPoolSlot(ctx context.Context, reg model.Registration, index int) error {
	if index < 0 || index >= model.PoolSize || reg.Builder.Mode != model.BuilderDedicated {
		return fmt.Errorf("%w: invalid dedicated builder slot %d", ports.ErrRegistrationConflict, index)
	}
	reg.Builder = reg.PoolBuilder(index)
	if err := verifyBuilder(ctx, reg); err != nil {
		return setupError(reg, err)
	}
	return nil
}
