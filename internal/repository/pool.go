package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"xcodequeue/internal/checkoutlock"
	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
	"xcodequeue/internal/worktreeid"
)

var _ ports.PoolRepository = (*Repository)(nil)

const poolSetupRecord = "slot-2.setup"

type slotSetup struct {
	Primary  model.WorktreeIdentity  `json:"primary"`
	Identity *model.WorktreeIdentity `json:"identity,omitempty"`
}

// PreparePool runs while the caller owns the worker, maintenance and slot-2
// checkout locks. Create the worktree without checkout, bind its identity,
// then allow Git to populate it under the inherited lock.
func (r *Repository) PreparePool(ctx context.Context, reg model.Registration) ([model.PoolSize]model.WorktreeIdentity, error) {
	var identities [model.PoolSize]model.WorktreeIdentity
	record, err := r.readyRegistration(ctx, reg.Repository)
	if err != nil {
		return identities, err
	}
	if record.Registration != reg || reg.Builder.Mode != model.BuilderDedicated {
		return identities, fmt.Errorf("%w: a builder pool requires a dedicated registration", ports.ErrRegistrationConflict)
	}
	first, err := record.builder()
	if err != nil {
		return identities, err
	}
	if first.Identity.Root.Inode == 0 {
		return identities, errors.New("builder pool setup requires the registered primary checkout identity")
	}
	firstCtx, release, err := checkoutlock.Acquire(ctx, first)
	if err != nil {
		return identities, err
	}
	identities[0], err = captureBuilder(firstCtx, reg, first)
	release()
	if err != nil {
		return identities, err
	}

	second := reg.PoolBuilder(1)
	if checkoutlock.Identity(ctx, second).Inode == 0 {
		return identities, errors.New("builder pool setup has no slot-2 checkout lock")
	}
	identities[1], err = prepareSecondSlot(ctx, reg, second, identities[0])
	return identities, err
}

func prepareSecondSlot(ctx context.Context, reg model.Registration, builder model.Builder, primary model.WorktreeIdentity) (model.WorktreeIdentity, error) {
	stateDir := reg.Repository.StateDir
	marker := filepath.Join(stateDir, poolSetupRecord)
	record := slotSetup{Primary: primary}
	data, err := os.ReadFile(marker)
	switch {
	case err == nil:
		record = slotSetup{}
		if err := json.Unmarshal(data, &record); err != nil {
			return model.WorktreeIdentity{}, fmt.Errorf("unverified pool setup record %q: %w", marker, err)
		}
		if record.Primary != primary {
			return model.WorktreeIdentity{}, errors.New("the first worktree identity changed during pool setup")
		}
	case !errors.Is(err, os.ErrNotExist):
		return model.WorktreeIdentity{}, err
	}
	if record.Identity != nil {
		actual, err := captureBuilder(ctx, reg, builder)
		if err == nil && actual != *record.Identity {
			err = fmt.Errorf("worktree identity changed at %q; return the registered worktree to this path", builder.Path)
		}
		return actual, err
	}
	created, err := createBuilderAt(ctx, reg.Repository, builder.Path, false, func() error {
		return writeSetupRecord(stateDir, poolSetupRecord, record)
	})
	if err != nil {
		return model.WorktreeIdentity{}, fmt.Errorf("prepare builder slot %q: %w", builder.Path, err)
	}
	identity, err := captureBuilder(ctx, reg, builder)
	if err != nil {
		return model.WorktreeIdentity{}, err
	}
	if err := verifyBoundRoot(builder.Path, created, identity); err != nil {
		return model.WorktreeIdentity{}, err
	}
	record.Identity = &identity
	if err := writeSetupRecord(stateDir, poolSetupRecord, record); err != nil {
		return model.WorktreeIdentity{}, err
	}

	// Only the process that just created and bound this checkout may
	// populate it. A retry verifies its state without discarding changes.
	current, err := captureBuilder(ctx, reg, builder)
	if err != nil {
		return model.WorktreeIdentity{}, err
	}
	if current != identity {
		return model.WorktreeIdentity{}, fmt.Errorf("worktree identity changed at %q before checkout", builder.Path)
	}
	if err := ctx.Err(); err != nil {
		return model.WorktreeIdentity{}, err
	}
	_, err = git(context.WithoutCancel(ctx), builder.Path, "", builderGitArgs(
		"reset", "--hard", "--no-recurse-submodules", "HEAD")...)
	return identity, errors.Join(err, ctx.Err())
}

func captureBuilder(ctx context.Context, reg model.Registration, builder model.Builder) (model.WorktreeIdentity, error) {
	reg.Builder = builder
	gitDir, err := builderGitDir(ctx, reg)
	if err != nil {
		return model.WorktreeIdentity{}, setupError(reg, err)
	}
	// The inherited descriptor can remain locked while its directory entry
	// is replaced. Check the entry after Git discovery, including on the
	// last probe before populating the new slot.
	if builder.Identity.Lock.Inode == 0 {
		builder.Identity.Lock = checkoutlock.Identity(ctx, builder)
	}
	if err := checkoutlock.CheckIdentity(builder); err != nil {
		return model.WorktreeIdentity{}, err
	}
	if builder.Identity.Root.Inode != 0 {
		if err := worktreeid.Verify(builder.Path, gitDir, builder.GitCommonDir, builder.Identity); err != nil {
			return model.WorktreeIdentity{}, err
		}
		// Promote the verified identity, never a fresh observation of the
		// path. Keep the existing pool and setup record formats.
		id := builder.Identity
		id.Common = model.FileIdentity{}
		return id, nil
	}
	return worktreeid.Capture(builder.Path, gitDir, "", builder.Identity.Lock)
}
