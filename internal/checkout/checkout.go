// Package checkout stages and restores the registered Git builder.
package checkout

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"xcodequeue/internal/assets"
	"xcodequeue/internal/checkoutlock"
	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// Git implements the checkout port. The caller owns registration and the lease.
type Git struct{}

var _ ports.Checkout = (*Git)(nil)

// New returns a Git checkout implementation with no process-local recovery state.
func New() *Git { return &Git{} }

func (*Git) VerifyIdentity(ctx context.Context, builder model.Builder) error {
	_, err := openWorktree(ctx, builder)
	return err
}

func (*Git) Preflight(ctx context.Context, builder model.Builder, commit string) (model.SavedCheckout, error) {
	ctx, release, err := checkoutlock.Acquire(ctx, builder)
	if err != nil {
		return model.SavedCheckout{}, err
	}
	defer release()
	_, saved, err := prepare(ctx, builder, commit)
	return saved, err
}

func (*Git) Stage(ctx context.Context, builder model.Builder, commit string, saved model.SavedCheckout) error {
	ctx, release, err := checkoutlock.Acquire(ctx, builder)
	if err != nil {
		return err
	}
	defer release()
	worktree, current, err := prepare(ctx, builder, commit)
	if err != nil {
		return err
	}
	if current != saved {
		return unsafe(builder, fmt.Errorf("checkout changed since preflight (expected %s, found %s)", describe(saved), describe(current)))
	}

	if err := worktree.switchTo(ctx, model.SavedCheckout{Commit: commit}); err != nil {
		return fmt.Errorf("stage commit %s in %q: %w", commit, builder.Path, err)
	}
	if err := worktree.verify(ctx, model.SavedCheckout{Commit: commit}); err != nil {
		return unsafe(builder, err)
	}
	return nil
}

func (*Git) Restore(ctx context.Context, builder model.Builder, commit string, saved model.SavedCheckout) error {
	ctx, release, err := checkoutlock.Acquire(ctx, builder)
	if err != nil {
		return err
	}
	defer release()
	if err := restore(ctx, builder, commit, saved); err != nil {
		return unsafe(builder, err)
	}
	return nil
}

func prepare(ctx context.Context, builder model.Builder, commit string) (worktree, model.SavedCheckout, error) {
	tree, err := openWorktree(ctx, builder)
	if err != nil {
		return "", model.SavedCheckout{}, unsafe(builder, err)
	}
	if err := tree.verifyCommit(ctx, commit); err != nil {
		return "", model.SavedCheckout{}, unsafe(builder, err)
	}
	current, err := tree.head(ctx)
	if err != nil {
		return "", model.SavedCheckout{}, unsafe(builder, err)
	}
	index, err := tree.cleanIndex(ctx)
	if err != nil {
		return "", model.SavedCheckout{}, preflightError(builder, err)
	}
	if err := tree.checkCollisions(ctx, index, current.Commit, commit); err != nil {
		return "", model.SavedCheckout{}, preflightError(builder, err)
	}
	return tree, current, nil
}

func restore(ctx context.Context, builder model.Builder, commit string, saved model.SavedCheckout) error {
	if !validCommit(commit) || !validCommit(saved.Commit) {
		return fmt.Errorf("expected full commit IDs for staged and original checkouts")
	}
	tree, err := openWorktree(ctx, builder)
	if err != nil {
		return err
	}
	if saved.BranchRef != "" {
		if !strings.HasPrefix(saved.BranchRef, "refs/heads/") {
			return fmt.Errorf("invalid original branch ref %q", saved.BranchRef)
		}
		tip, err := tree.run(ctx, "show-ref", "--verify", "--hash", "--", saved.BranchRef)
		if err != nil {
			return fmt.Errorf("read original branch %q: %w", saved.BranchRef, err)
		}
		if trimLine(tip) != saved.Commit {
			return fmt.Errorf("original branch %q moved from %s to %s", saved.BranchRef, saved.Commit, trimLine(tip))
		}
	}

	current, err := tree.head(ctx)
	if err != nil {
		return err
	}
	staged := model.SavedCheckout{Commit: commit}
	if current != saved && current != staged {
		return fmt.Errorf("unexpected checkout %s (expected %s or %s)", describe(current), describe(staged), describe(saved))
	}
	index, err := tree.cleanIndex(ctx)
	if errors.Is(err, errConflict) && current == staged {
		if normalizeErr := tree.restoreAssetPointers(ctx, commit); normalizeErr != nil {
			return errors.Join(err, normalizeErr)
		}
		index, err = tree.cleanIndex(ctx)
	}
	if err != nil {
		return err
	}
	if current == saved {
		return nil
	}
	if err := tree.verifyCommit(ctx, saved.Commit); err != nil {
		return err
	}
	if err := tree.checkCollisions(ctx, index, current.Commit, saved.Commit); err != nil {
		return err
	}
	if err := tree.switchTo(ctx, saved); err != nil {
		return fmt.Errorf("restore %s: %w", describe(saved), err)
	}
	return tree.verify(ctx, saved)
}

func (tree worktree) restoreAssetPointers(ctx context.Context, commit string) error {
	status, err := tree.trackedStatus(ctx)
	if err != nil {
		return err
	}
	var paths []string
	for _, entry := range nulFields(status) {
		name, modified := strings.CutPrefix(entry, " M ")
		if !modified || name == "" {
			return fmt.Errorf("checkout has a change outside the working copy of a tracked file: %q", entry)
		}
		paths = append(paths, name)
	}
	if len(paths) == 0 {
		return nil
	}
	commonDir, err := tree.gitPath(ctx, "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	return assets.RestorePointers(ctx, string(tree), commonDir, commit, paths)
}

func describe(saved model.SavedCheckout) string {
	if saved.BranchRef != "" {
		return fmt.Sprintf("%s at %s", saved.BranchRef, saved.Commit)
	}
	return "detached HEAD at " + saved.Commit
}

func unsafe(builder model.Builder, err error) error {
	return fmt.Errorf("%w in %q: %w", ports.ErrCheckoutUnsafe, builder.Path, err)
}

func preflightError(builder model.Builder, err error) error {
	if errors.Is(err, errConflict) {
		return fmt.Errorf("%w in %q: %v", ports.ErrBuilderBusy, builder.Path, err)
	}
	return unsafe(builder, err)
}
