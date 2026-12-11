package checkout

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
	"xcodequeue/internal/repository"
)

var _ ports.SnapshotCheckout = (*Git)(nil)

func (*Git) IsLegacySnapshot(ctx context.Context, builder model.Builder, commit string) (bool, error) {
	if !validCommit(commit) {
		return false, errors.New("expected a full source commit ID")
	}
	tree := worktree{path: builder.Path}
	raw, err := tree.run(ctx, "cat-file", "commit", commit)
	if err != nil {
		return false, err
	}
	headers, message, ok := bytes.Cut(raw, []byte("\n\n"))
	return ok && string(message) == "XcodeQueue worktree snapshot\n" &&
		bytes.Contains(headers, []byte("\nauthor XcodeQueue <snapshot@xcodequeue.invalid> ")) &&
		bytes.Contains(headers, []byte("\ncommitter XcodeQueue <snapshot@xcodequeue.invalid> ")), nil
}

func (*Git) PreflightSnapshot(ctx context.Context, builder model.Builder, source model.Source) (model.SavedCheckout, error) {
	if err := separateSnapshotWorktrees(builder, source); err != nil {
		return model.SavedCheckout{}, err
	}
	_, saved, cleanup, err := prepare(ctx, builder, source.Commit, true)
	defer cleanup()
	return saved, err
}

func (*Git) StageSnapshot(ctx context.Context, builder model.Builder, source model.Source, saved model.SavedCheckout) error {
	if err := separateSnapshotWorktrees(builder, source); err != nil {
		return err
	}
	return stage(ctx, builder, source.Commit, saved, true)
}

func (*Git) RestoreSnapshot(ctx context.Context, builder model.Builder, commit string, saved model.SavedCheckout) error {
	if err := restore(ctx, builder, commit, saved, true); err != nil {
		return unsafe(builder, err)
	}
	return nil
}

func (*Git) VerifySnapshot(ctx context.Context, builder model.Builder, commit string) error {
	tree, err := openWorktree(ctx, builder)
	if err != nil {
		return err
	}
	head, err := tree.head(ctx)
	if err != nil {
		return err
	}
	if head != (model.SavedCheckout{Commit: commit}) {
		return fmt.Errorf("builder checkout is %s, expected detached HEAD at %s", describe(head), commit)
	}
	// Check the index independently from the worktree without invoking a
	// filter. The byte verifier also covers entries Git considers unchanged.
	if err := tree.verifySnapshotIndex(ctx, commit); err != nil {
		return err
	}
	return repository.VerifySnapshotFiles(ctx, builder.Path, commit, nil)
}

func (tree worktree) verifySnapshotIndex(ctx context.Context, commit string) error {
	_, err := tree.run(ctx, "diff-index", "--cached", "--quiet", "--no-ext-diff", "--no-textconv",
		"--ignore-submodules=none", commit, "--")
	if exitedWith(err, 1) {
		return fmt.Errorf("%w: builder index differs from %s", errConflict, commit)
	}
	return err
}

func separateSnapshotWorktrees(builder model.Builder, source model.Source) error {
	if builder.Path == source.Worktree {
		return ports.ErrSnapshotSourceBuilder
	}
	a, err := os.Stat(builder.Path)
	if err != nil {
		return err
	}
	b, err := os.Stat(source.Worktree)
	if errors.Is(err, os.ErrNotExist) {
		return nil // The admitted object is independent of the source worktree.
	}
	if err != nil {
		return err
	}
	if os.SameFile(a, b) {
		return ports.ErrSnapshotSourceBuilder
	}
	return nil
}

// rawView gives Git the real builder's HEAD and index plus a private common
// directory containing minimal config and highest-priority raw attributes.
// This prevents a live change to repository config or info/attributes from
// activating a filter, including while a Git subprocess is starting.
func (tree worktree) rawView(ctx context.Context, saved model.SavedCheckout) (worktree, func(), error) {
	cleanup := func() {}
	dir, err := tree.gitPath(ctx, "--absolute-git-dir")
	if err != nil {
		return tree, cleanup, err
	}
	common, err := tree.gitPath(ctx, "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return tree, cleanup, err
	}
	refs, err := tree.run(ctx, "config", "--get", "extensions.refStorage")
	if err != nil && !exitedWith(err, 1) {
		return tree, cleanup, err
	}
	if len(refs) != 0 && trimLine(refs) != "files" {
		return tree, cleanup, fmt.Errorf("snapshot staging requires Git's files ref backend, found %q", trimLine(refs))
	}
	format := "sha1"
	if len(saved.Commit) == 64 {
		format = "sha256"
	}

	// Carry only filesystem compatibility options from the real repo.
	flags := []string{"-c", "core.bare=false", "-c", "core.filemode=true", "-c", "core.symlinks=true"}
	config, err := tree.run(ctx, "config", "--type=bool", "--get-regexp", `^core\.(ignorecase|precomposeunicode|protecthfs|protectntfs)$`)
	if err != nil && !exitedWith(err, 1) {
		return tree, cleanup, err
	}
	for line := range strings.SplitSeq(trimLine(config), "\n") {
		if key, value, ok := strings.Cut(line, " "); ok {
			flags = append(flags, "-c", key+"="+value)
		}
	}
	rawDir, err := os.MkdirTemp(common, "xq-raw-checkout-*")
	if err != nil {
		return tree, cleanup, err
	}
	cleanup = func() { _ = os.RemoveAll(rawDir) }
	isolated := worktree{path: rawDir, env: []string{
		"GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_SYSTEM=" + os.DevNull,
		"GIT_ATTR_NOSYSTEM=1", "GIT_ALLOW_PROTOCOL=",
	}}
	if _, err := isolated.run(ctx, "init", "--quiet", "--bare", "--template=", "--object-format="+format, rawDir); err != nil {
		return tree, cleanup, err
	}
	if err := os.Mkdir(filepath.Join(rawDir, "info"), 0o700); err != nil {
		return tree, cleanup, err
	}
	if err := os.WriteFile(filepath.Join(rawDir, "info", "attributes"),
		[]byte("* -filter -text -crlf -eol -ident -working-tree-encoding\n"), 0o600); err != nil {
		return tree, cleanup, err
	}

	objects := "GIT_OBJECT_DIRECTORY=" + filepath.Join(common, "objects")
	isolated.env = append(isolated.env, objects)
	if saved.BranchRef != "" {
		if _, err := isolated.run(ctx, "update-ref", saved.BranchRef, saved.Commit); err != nil {
			return tree, cleanup, err
		}
	}
	tree.flags = flags
	tree.env = append(isolated.env, "GIT_DIR="+dir, "GIT_COMMON_DIR="+rawDir, "GIT_WORK_TREE="+tree.path)
	return tree, cleanup, nil
}

func (tree worktree) checkBranchOwner(ctx context.Context, ref string) error {
	if ref == "" {
		return nil
	}
	raw, err := tree.run(ctx, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return err
	}
	var checkout string
	for field := range strings.SplitSeq(string(raw), "\x00") {
		if name, ok := strings.CutPrefix(field, "worktree "); ok {
			checkout = name
		}
		if field == "branch "+ref && checkout != tree.path {
			return fmt.Errorf("original branch %q is now checked out in %q", ref, checkout)
		}
	}
	return nil
}

func (tree worktree) verifyPathsBeingReplaced(ctx context.Context, from, to string) error {
	raw, err := tree.run(ctx, "diff-tree", "--no-commit-id", "--name-only", "--no-renames", "-r", "-z", from, to, "--")
	if err != nil {
		return err
	}
	names := nulFields(raw)
	if len(names) == 0 {
		return nil
	}
	// Only verify existing paths the switch could replace. The separate
	// launch check verifies every target entry once.
	if err := repository.VerifySnapshotFiles(ctx, tree.path, from, names); err != nil {
		return fmt.Errorf("%w: builder has non-raw bytes at a path being replaced: %v", errConflict, err)
	}
	return nil
}
