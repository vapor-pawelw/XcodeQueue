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
	return preflight(ctx, builder, commit, false)
}

func preflight(ctx context.Context, builder model.Builder, commit string, snapshot bool) (model.SavedCheckout, error) {
	ctx, release, err := checkoutlock.Acquire(ctx, builder)
	if err != nil {
		return model.SavedCheckout{}, err
	}
	defer release()
	_, saved, cleanup, err := prepare(ctx, builder, commit, snapshot)
	defer cleanup()
	return saved, err
}

func (*Git) Stage(ctx context.Context, builder model.Builder, commit string, saved model.SavedCheckout) error {
	return stage(ctx, builder, commit, saved, false)
}

func stage(ctx context.Context, builder model.Builder, commit string, saved model.SavedCheckout, snapshot bool) error {
	ctx, release, err := checkoutlock.Acquire(ctx, builder)
	if err != nil {
		return err
	}
	defer release()
	worktree, current, cleanup, err := prepare(ctx, builder, commit, snapshot)
	defer cleanup()
	if err != nil {
		return err
	}
	if current != saved {
		return unsafe(builder, fmt.Errorf("checkout changed since preflight (expected %s, found %s)", describe(saved), describe(current)))
	}
	if snapshot {
		if err := worktree.verifyPathsBeingReplaced(ctx, current.Commit, commit); err != nil {
			return preflightError(builder, err)
		}
	}
	if err := recheckBinding(ctx, builder); err != nil {
		return unsafe(builder, err)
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
	if err := restore(ctx, builder, commit, saved, false); err != nil {
		return unsafe(builder, err)
	}
	return nil
}

func prepare(ctx context.Context, builder model.Builder, commit string, snapshot bool) (worktree, model.SavedCheckout, func(), error) {
	cleanup := func() {}
	tree, err := openWorktree(ctx, builder)
	if err != nil {
		return worktree{}, model.SavedCheckout{}, cleanup, unsafe(builder, err)
	}
	if err := tree.verifyCommit(ctx, commit); err != nil {
		return worktree{}, model.SavedCheckout{}, cleanup, unsafe(builder, err)
	}
	current, err := tree.head(ctx)
	if err != nil {
		return worktree{}, model.SavedCheckout{}, cleanup, unsafe(builder, err)
	}
	if snapshot {
		tree, cleanup, err = tree.rawView(ctx, current)
		if err != nil {
			return worktree{}, model.SavedCheckout{}, cleanup, unsafe(builder, err)
		}
	}
	index, err := tree.cleanIndex(ctx)
	if err != nil {
		return worktree{}, model.SavedCheckout{}, cleanup, preflightError(builder, err)
	}
	if err := tree.checkCollisions(ctx, index, current.Commit, commit); err != nil {
		return worktree{}, model.SavedCheckout{}, cleanup, preflightError(builder, err)
	}
	return tree, current, cleanup, nil
}

func restore(ctx context.Context, builder model.Builder, commit string, saved model.SavedCheckout, snapshot bool) error {
	if !validCommit(commit) || !validCommit(saved.Commit) {
		return fmt.Errorf("expected full commit IDs for staged and original checkouts")
	}
	ctx, release, err := checkoutlock.Acquire(ctx, builder)
	if err != nil {
		return err
	}
	defer release()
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
	realTree := tree
	if snapshot {
		if err := tree.checkBranchOwner(ctx, saved.BranchRef); err != nil {
			return err
		}
		var cleanup func()
		tree, cleanup, err = tree.rawView(ctx, saved)
		defer cleanup()
		if err != nil {
			return err
		}
	}
	index, err := tree.cleanIndex(ctx)
	if errors.Is(err, errConflict) && current == staged {
		if normalizeErr := tree.restoreAssetPointers(ctx, builder, commit); normalizeErr != nil {
			return errors.Join(err, normalizeErr)
		}
		index, err = tree.cleanIndex(ctx)
	}
	if err != nil {
		return err
	}
	if current == saved {
		return recheckBinding(ctx, builder)
	}
	if err := tree.verifyCommit(ctx, saved.Commit); err != nil {
		return err
	}
	if err := tree.checkCollisions(ctx, index, current.Commit, saved.Commit); err != nil {
		return err
	}
	if err := recheckBinding(ctx, builder); err != nil {
		return err
	}
	if err := tree.switchTo(ctx, saved); err != nil {
		return fmt.Errorf("restore %s: %w", describe(saved), err)
	}
	if snapshot {
		actual, err := realTree.head(ctx)
		if err != nil {
			return err
		}
		if actual != saved {
			return fmt.Errorf("restore point changed: expected %s, found %s", describe(saved), describe(actual))
		}
	}
	if err := tree.verify(ctx, saved); err != nil {
		return err
	}
	return recheckBinding(ctx, builder)
}

// Collision checks, snapshot verification and Git filters can be slow.
// Reopen the real checkout immediately before switching and before reporting
// restoration, never through a snapshot's temporary Git environment.
func recheckBinding(ctx context.Context, builder model.Builder) error {
	if builder.GitCommonDir == "" {
		return nil
	}
	if err := checkoutlock.CheckIdentity(builder); err != nil {
		return err
	}
	_, err := openWorktree(ctx, builder)
	return err
}

func (tree worktree) restoreAssetPointers(ctx context.Context, builder model.Builder, commit string) error {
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
	if builder.GitCommonDir == "" {
		realTree := worktree{path: tree.path}
		builder.GitCommonDir, err = realTree.gitPath(ctx, "--path-format=absolute", "--git-common-dir")
		if err != nil {
			return err
		}
	}
	return assets.RestorePointers(ctx, builder, commit, paths)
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
