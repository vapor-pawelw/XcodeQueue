package checkout

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"xcodequeue/internal/checkoutlock"
	"xcodequeue/internal/model"
	"xcodequeue/internal/worktreeid"
)

type worktree struct {
	path  string
	env   []string
	flags []string
}

func openWorktree(ctx context.Context, builder model.Builder) (worktree, error) {
	if !filepath.IsAbs(builder.Path) {
		return worktree{}, fmt.Errorf("builder path must be absolute")
	}
	path, err := filepath.EvalSymlinks(builder.Path)
	if err != nil {
		return worktree{}, err
	}
	tree := worktree{path: path}
	root, err := tree.gitPath(ctx, "--show-toplevel")
	if err != nil {
		return worktree{}, err
	}
	if path != root || (builder.GitCommonDir != "" && path != builder.Path) {
		return worktree{}, fmt.Errorf("builder path does not identify the expected worktree root (found %q)", root)
	}
	sparse, err := tree.run(ctx, "config", "--type=bool", "--get", "core.sparseCheckout")
	if err != nil && !exitedWith(err, 1) {
		return worktree{}, err
	}
	if trimLine(sparse) == "true" {
		return worktree{}, fmt.Errorf("sparse checkout cannot be verified for staging and restoration")
	}
	links, err := readGitLinks(builder)
	if err != nil {
		return worktree{}, err
	}
	gitDir, err := tree.gitPath(ctx, "--absolute-git-dir")
	if err != nil {
		return worktree{}, err
	}
	commonDir, err := tree.gitPath(ctx, "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return worktree{}, err
	}
	switch {
	case builder.Mode == model.BuilderMain && gitDir == commonDir:
	case builder.Mode == model.BuilderDedicated && gitDir != commonDir:
	default:
		return worktree{}, fmt.Errorf("worktree does not match registered builder mode %q", builder.Mode)
	}

	for _, marker := range []string{
		"index.lock", "HEAD.lock", "MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD",
		"rebase-apply", "rebase-merge", "sequencer", "BISECT_START",
	} {
		state := filepath.Join(gitDir, marker)
		if _, err := os.Lstat(state); err == nil {
			return worktree{}, fmt.Errorf("Git operation or lock present at %q", state)
		} else if !errors.Is(err, os.ErrNotExist) {
			return worktree{}, err
		}
	}
	// A Git probe may finish in a worktree that was moved while it ran.
	// Verify the live directory entries after the last Git subprocess.
	if builder.GitCommonDir != "" {
		if commonDir != builder.GitCommonDir {
			return worktree{}, fmt.Errorf("worktree %q no longer belongs to %q", path, builder.GitCommonDir)
		}
		if err := worktreeid.Verify(path, gitDir, commonDir, builder.Identity); err != nil {
			return worktree{}, err
		}
		if builder.Mode == model.BuilderDedicated {
			if err := worktreeid.VerifyBacklink(path, gitDir); err != nil {
				return worktree{}, err
			}
		}
		current, err := readGitLinks(builder)
		if err != nil {
			return worktree{}, err
		}
		if current != links {
			return worktree{}, fmt.Errorf("worktree identity changed at %q during Git discovery", path)
		}
	}
	if builder.MutationLock != "" {
		if err := checkoutlock.CheckIdentity(builder); err != nil {
			return worktree{}, err
		}
	}
	return tree, nil
}

// A .git file can redirect Git without replacing either directory inode.
// Compare the links on both sides of Git's own path resolution, so a change
// between queries cannot combine one checkout's admin directory with another's.
type gitLinks struct{ admin, common string }

func readGitLinks(b model.Builder) (gitLinks, error) {
	var links gitLinks
	if b.GitCommonDir == "" || b.Identity.GitDir == "" {
		return links, nil
	}
	var err error
	dotGit := filepath.Join(b.Path, ".git")
	if dotGit != b.Identity.GitDir {
		links.admin, err = readGitLink(dotGit)
		if err != nil {
			return links, err
		}
	}
	if b.Mode == model.BuilderDedicated {
		links.common, err = readGitLink(filepath.Join(b.Identity.GitDir, "commondir"))
	}
	return links, err
}

func readGitLink(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return os.Readlink(path)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("unexpected Git metadata at %q", path)
	}
	data, err := os.ReadFile(path)
	return string(data), err
}

func (tree worktree) gitPath(ctx context.Context, args ...string) (string, error) {
	out, err := tree.run(ctx, append([]string{"rev-parse"}, args...)...)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(trimLine(out))
}

func validCommit(commit string) bool {
	if len(commit) != 40 && len(commit) != 64 {
		return false
	}
	return strings.Trim(commit, "0123456789abcdef") == ""
}

func (tree worktree) verifyCommit(ctx context.Context, commit string) error {
	if !validCommit(commit) {
		return fmt.Errorf("expected a full commit object ID, got %q", commit)
	}
	out, err := tree.run(ctx, "rev-parse", "--verify", commit+"^{commit}")
	if err != nil {
		return fmt.Errorf("resolve commit %s: %w", commit, err)
	}
	if trimLine(out) != commit {
		return fmt.Errorf("%s does not identify a commit object", commit)
	}
	return nil
}

func (tree worktree) head(ctx context.Context) (model.SavedCheckout, error) {
	branch, err := tree.run(ctx, "symbolic-ref", "--quiet", "--no-recurse", "HEAD")
	if err != nil && !exitedWith(err, 1) {
		return model.SavedCheckout{}, err
	}
	ref := trimLine(branch)
	if ref != "" && !strings.HasPrefix(ref, "refs/heads/") {
		return model.SavedCheckout{}, fmt.Errorf("HEAD refers to unexpected ref %q", ref)
	}
	commit, err := tree.run(ctx, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return model.SavedCheckout{}, fmt.Errorf("resolve builder HEAD: %w", err)
	}
	return model.SavedCheckout{BranchRef: ref, Commit: trimLine(commit)}, nil
}

func (tree worktree) verify(ctx context.Context, expected model.SavedCheckout) error {
	current, err := tree.head(ctx)
	if err != nil {
		return err
	}
	if current != expected {
		return fmt.Errorf("expected %s, found %s", describe(expected), describe(current))
	}
	_, err = tree.cleanIndex(ctx)
	return err
}

func (tree worktree) switchTo(ctx context.Context, target model.SavedCheckout) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	args := []string{"switch", "--no-guess", "--no-overwrite-ignore", "--no-recurse-submodules"}
	if target.BranchRef == "" {
		args = append(args, "--detach", "--", target.Commit)
	} else {
		if len(tree.env) != 0 {
			// Snapshot restoration checks branch ownership in the real
			// repository before switching through the private Git directory.
			args = append(args, "--ignore-other-worktrees")
		}
		args = append(args, "--", strings.TrimPrefix(target.BranchRef, "refs/heads/"))
	}
	// Once Git starts writing files, let it release its index lock and finish
	// its filters before the caller can attempt restoration.
	_, err := tree.run(context.WithoutCancel(ctx), args...)
	return errors.Join(err, ctx.Err())
}

func (tree worktree) run(ctx context.Context, args ...string) ([]byte, error) {
	options := []string{"-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false"}
	options = append(options, tree.flags...)
	cmd := exec.CommandContext(ctx, "git", append(options, args...)...)
	cmd.Dir = tree.path
	checkoutlock.Inherit(ctx, cmd)
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "GIT_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_OPTIONAL_LOCKS=0", "GIT_LFS_SKIP_SMUDGE=1",
		"GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1", "GIT_NO_REPLACE_OBJECTS=1")
	cmd.Env = append(cmd.Env, tree.env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			return nil, fmt.Errorf("git %s: %w", args[0], err)
		}
		return nil, fmt.Errorf("git %s: %w: %s", args[0], err, detail)
	}
	return out, nil
}

func exitedWith(err error, status int) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == status
}

func trimLine(out []byte) string {
	return strings.TrimSuffix(string(out), "\n")
}
