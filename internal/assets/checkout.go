package assets

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"xcodequeue/internal/checkoutlock"
	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
	"xcodequeue/internal/worktreeid"
)

type builderRoot struct {
	*os.Root
	builder  model.Builder
	gitFiles []checkoutEntry
}

type checkoutEntry struct {
	path string
	info os.FileInfo
}

// Pointer discovery can be slow. Recheck detached HEAD and the real Git
// directory together, then verify the descriptor that will receive writes.
func openBuilderRoot(ctx context.Context, b model.Builder, commit string) (*builderRoot, error) {
	root := &builderRoot{builder: b}
	if b.Identity.Root.Inode == 0 {
		dir, err := os.OpenRoot(b.Path)
		if err != nil {
			return nil, err
		}
		root.Root = dir
		return root, nil
	}
	// Observe the Git files before probing so a change during the probe
	// invalidates its result. The directory identities come from registration.
	paths := []string{filepath.Join(b.Identity.GitDir, "HEAD")}
	if b.Mode == model.BuilderDedicated {
		paths = append(paths, filepath.Join(b.Path, ".git"), filepath.Join(b.Identity.GitDir, "gitdir"),
			filepath.Join(b.Identity.GitDir, "commondir"))
	}
	for _, path := range paths {
		info, err := os.Lstat(path)
		if err != nil {
			return nil, err
		}
		root.gitFiles = append(root.gitFiles, checkoutEntry{path: path, info: info})
	}
	// A linked checkout can keep its own HEAD and admin directory while
	// commondir changes during pointer discovery. Bind both after the scan.
	if err := verifyCommonDirectory(ctx, b.Path, b.GitCommonDir); err != nil {
		return nil, fmt.Errorf("%w: %w", ports.ErrCheckoutUnsafe, err)
	}
	raw, err := git(ctx, b.Path, "rev-parse", "--absolute-git-dir", "HEAD", "--symbolic-full-name", "HEAD").Output()
	if err != nil {
		return nil, fmt.Errorf("resolve builder Git directory: %w", err)
	}
	dir, ok := strings.CutSuffix(string(raw), "\n"+commit+"\nHEAD\n")
	if !ok {
		return nil, fmt.Errorf("builder HEAD is not detached at %s", commit)
	}
	gitDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	root.Root, err = worktreeid.OpenRoot(b, gitDir)
	if err != nil {
		return nil, err
	}
	if err := root.checkBinding(ctx); err != nil {
		root.Close()
		return nil, err
	}
	return root, nil
}

// A pinned directory descriptor can still refer to a displaced worktree.
// Check the names, including both sides of a linked checkout, without running
// Git for each asset. The lock path is the last check before the write.
func (root *builderRoot) checkBinding(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// A displaced checkout and a lost lock can occur together. Preserve
	// lock failures so restoration can hold dispatch across the pool.
	return errors.Join(root.checkWorktree(), checkoutlock.CheckHeld(ctx, root.builder), ctx.Err())
}

func (root *builderRoot) checkWorktree() error {
	b := root.builder
	// Compare device and inode directly to avoid allocating a FileInfo for
	// every registered directory twice per asset.
	for _, dir := range [...]struct {
		path string
		id   model.FileIdentity
	}{
		{b.Path, b.Identity.Root},
		{b.Identity.GitDir, b.Identity.Admin},
		{b.GitCommonDir, b.Identity.Common},
	} {
		if dir.id.Inode == 0 {
			continue
		}
		var current syscall.Stat_t
		if err := syscall.Lstat(dir.path, &current); err != nil {
			return fmt.Errorf("%w: inspect %q: %w", ports.ErrCheckoutUnsafe, dir.path, err)
		}
		if current.Ino != dir.id.Inode || uint64(current.Dev) != dir.id.Device ||
			current.Mode&syscall.S_IFMT != syscall.S_IFDIR {
			return fmt.Errorf("%w: worktree identity changed at %q", ports.ErrCheckoutUnsafe, dir.path)
		}
	}
	for _, entry := range root.gitFiles {
		info, err := os.Lstat(entry.path)
		if err != nil {
			return fmt.Errorf("%w: %w", ports.ErrCheckoutUnsafe, err)
		}
		if !os.SameFile(info, entry.info) || info.Size() != entry.info.Size() ||
			!info.ModTime().Equal(entry.info.ModTime()) {
			return fmt.Errorf("%w: worktree identity changed at %q", ports.ErrCheckoutUnsafe, entry.path)
		}
	}
	return nil
}
