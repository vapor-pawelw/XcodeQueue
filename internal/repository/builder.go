package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"xcodequeue/internal/checkoutlock"
	"xcodequeue/internal/fileid"
	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
	"xcodequeue/internal/worktreeid"
)

// Keep the checkout binding out of model.Registration. Queue state and
// released clients compare registrations by repository, mode and path.
func (record registrationRecord) builder() (model.Builder, error) {
	b := record.Registration.PoolBuilder(0)
	if record.Identity != nil {
		b.Identity = *record.Identity
		if b.Identity.Common.Inode == 0 {
			return model.Builder{}, fmt.Errorf("%w: missing Git common directory identity", ports.ErrRegistrationConflict)
		}
	} else {
		// Older pool promotions wrote the primary identity before creating
		// slot 2. Honor that evidence even if promotion was interrupted.
		data, err := os.ReadFile(filepath.Join(record.Registration.Repository.StateDir, poolSetupRecord))
		if errors.Is(err, os.ErrNotExist) {
			return b, nil // Legacy single builder.
		}
		if err != nil {
			return model.Builder{}, err
		}
		var setup slotSetup
		if err := json.Unmarshal(data, &setup); err != nil {
			return model.Builder{}, fmt.Errorf("unverified pool setup record: %w", err)
		}
		b.Identity = setup.Primary
	}
	id := b.Identity
	if !filepath.IsAbs(id.GitDir) || id.Root.Inode == 0 || id.Admin.Inode == 0 || id.Lock.Inode == 0 {
		return model.Builder{}, fmt.Errorf("%w: incomplete builder identity at %q", ports.ErrRegistrationConflict, b.Path)
	}
	return b, nil
}

// verify is read-only, including on legacy registrations. It is also used
// by repeated setup, which must never silently rebind a worktree.
func (record registrationRecord) verify(ctx context.Context) error {
	b, err := record.builder()
	if err != nil {
		return err
	}
	gitDir, err := builderGitDir(ctx, record.Registration)
	if err != nil {
		return err
	}
	if b.Identity.Root.Inode == 0 {
		return verifyLegacyBuilder(b, gitDir)
	}
	if err := checkoutlock.CheckIdentity(b); err != nil {
		return err
	}
	return worktreeid.Verify(b.Path, gitDir, b.GitCommonDir, b.Identity)
}

// A legacy dedicated worktree was created using its repository ID as the
// directory name. A different admin name (including a collision suffix) is
// ambiguous. Never enroll another worktree moved to the registered path.
func verifyLegacyBuilder(b model.Builder, gitDir string) error {
	if b.Mode == model.BuilderDedicated && gitDir != filepath.Join(b.GitCommonDir, "worktrees", filepath.Base(b.Path)) {
		return fmt.Errorf("%w: unexpected Git metadata %q for legacy builder %q; return the original worktree before upgrading", ports.ErrRegistrationConflict, gitDir, b.Path)
	}
	return nil
}

// SingleBuilder runs under the worker lock, before claiming or recovering
// any job. If a lease or block needs recovery, load the recorded identity
// even for a missing checkout. Recovery must retain the journal and pin.
func (r *Repository) SingleBuilder(ctx context.Context, snap model.QueueSnapshot) (model.Builder, error) {
	reg := snap.Registration
	record, err := r.readyRegistration(ctx, reg.Repository)
	if err != nil {
		return model.Builder{}, err
	}
	if record.Registration != reg || len(snap.Slots) != 0 {
		return model.Builder{}, ports.ErrRegistrationConflict
	}
	b, err := record.builder()
	if err != nil {
		return model.Builder{}, err
	}
	if b.Identity.Root.Inode != 0 {
		if snap.CanUpgradeState() {
			err = record.verify(ctx)
		}
		return b, err
	}
	if !snap.CheckoutVerified || !snap.CanUpgradeState() {
		return model.Builder{}, fmt.Errorf("%w: no registered worktree identity for interrupted operations in %q; preserve the checkout and queue state for inspection", ports.ErrRecoveryUnsafe, reg.Repository.StateDir)
	}
	lock, err := acquireSetupLock(ctx, reg.Repository.StateDir)
	if err != nil {
		return model.Builder{}, err
	}
	defer lock.Close()
	current, err := r.readyRegistration(ctx, reg.Repository)
	if err != nil {
		return model.Builder{}, err
	}
	if current.Registration != reg || current.Identity != nil {
		return model.Builder{}, fmt.Errorf("%w: registration changed during builder upgrade", ports.ErrRegistrationConflict)
	}
	return current.bind(ctx, false)
}

// bind is called under the setup lock, once on creation or on first safe
// use by a worker upgrading an idle registration. The same checkout lock
// follows this builder if a second slot is provisioned later.
func (record registrationRecord) bind(ctx context.Context, create bool) (model.Builder, error) {
	reg := record.Registration
	b := reg.PoolBuilder(0)
	ctx, release, err := checkoutlock.Acquire(ctx, b)
	if err != nil {
		return model.Builder{}, err
	}
	defer release()
	var initial os.FileInfo
	if create && b.Mode == model.BuilderDedicated {
		initial, err = createBuilder(ctx, record)
	} else {
		initial, err = os.Lstat(b.Path)
	}
	if err != nil {
		return model.Builder{}, err
	}
	gitDir, err := builderGitDir(ctx, reg)
	if err != nil {
		return model.Builder{}, err
	}
	if !create {
		if err := verifyLegacyBuilder(b, gitDir); err != nil {
			return model.Builder{}, err
		}
	}
	b.Identity, err = worktreeid.Capture(b.Path, gitDir, b.GitCommonDir, checkoutlock.Identity(ctx, b))
	if err != nil {
		return model.Builder{}, err
	}
	if err := verifyBoundRoot(b.Path, initial, b.Identity); err != nil {
		return model.Builder{}, err
	}
	record.Identity = &b.Identity
	if err := record.verify(ctx); err != nil {
		return model.Builder{}, err
	}
	return b, writeRegistration(record)
}

// Git discovery can outlast the directory at the builder path. Only bind
// the root we created or observed at the start of enrollment.
func verifyBoundRoot(path string, initial os.FileInfo, identity model.WorktreeIdentity) error {
	root, err := fileid.Of(initial)
	if err != nil {
		return err
	}
	if root != identity.Root {
		return fmt.Errorf("worktree identity changed at %q during registration", path)
	}
	return nil
}
