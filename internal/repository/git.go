package repository

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"

	"xcodequeue/internal/checkoutlock"
	"xcodequeue/internal/ports"
)

// git runs against either a specific checkout or the shared Git directory.
// Ignore inherited per-repository overrides, such as a hook's GIT_INDEX_FILE.
func git(ctx context.Context, dir, commonDir string, args ...string) ([]byte, error) {
	return runGitCommand(ctx, dir, commonDir, gitOptions{}, args...)
}

type gitOptions struct {
	input io.Reader
	env   []string
	// Match the worker's checkout environment when validating snapshot inputs.
	clearGitEnv bool
}

func runGitCommand(ctx context.Context, dir, commonDir string, invocation gitOptions, args ...string) ([]byte, error) {
	options := []string{"--no-optional-locks", "--no-replace-objects"}
	if commonDir != "" {
		options = append(options, "--git-dir="+commonDir)
	}
	cmd := exec.CommandContext(ctx, "git", append(options, args...)...)
	cmd.Dir = dir
	checkoutlock.Inherit(ctx, cmd)
	for _, entry := range cmd.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if invocation.clearGitEnv && strings.HasPrefix(key, "GIT_") {
			continue
		}
		switch key {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_IMPLICIT_WORK_TREE", "GIT_CONFIG",
			"GIT_INDEX_FILE", "GIT_PREFIX", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES",
			"GIT_SHALLOW_FILE", "GIT_GRAFT_FILE", "LC_ALL", "GIT_NO_LAZY_FETCH":
			continue
		}
		cmd.Env = append(cmd.Env, entry)
	}
	cmd.Env = append(cmd.Env, "LC_ALL=C", "GIT_NO_LAZY_FETCH=1")
	cmd.Env = append(cmd.Env, invocation.env...)
	cmd.Stdin = invocation.input
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func exitCode(err error, code int) bool {
	var status *exec.ExitError
	return errors.As(err, &status) && status.ExitCode() == code
}

func gitLine(out []byte) string {
	return strings.TrimSuffix(string(out), "\n")
}

func notGitRepository(err error) bool {
	// With LC_ALL=C, exhausted discovery says "(or any ...)".
	// "not a git repository: PATH" can mean that a linked checkout's
	// metadata has moved. Its queue membership is unknown in that case.
	return exitCode(err, 128) && strings.Contains(err.Error(), "not a git repository (or any ")
}

func gitLocation(ctx context.Context, cwd string) (root, commonDir string, err error) {
	out, err := git(ctx, cwd, "", "rev-parse", "--show-toplevel")
	if err != nil {
		if notGitRepository(err) || (exitCode(err, 128) &&
			strings.Contains(err.Error(), "must be run in a work tree")) {
			return "", "", fmt.Errorf("%w: %s", ports.ErrNotRepository, cwd)
		}
		return "", "", err
	}
	root, err = filepath.EvalSymlinks(gitLine(out))
	if err != nil {
		return "", "", err
	}
	out, err = git(ctx, cwd, "", "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", "", err
	}
	commonDir, err = filepath.EvalSymlinks(gitLine(out))
	return root, commonDir, err
}

type worktree struct {
	path string
	bare bool
}

func listWorktrees(ctx context.Context, commonDir string) ([]worktree, error) {
	out, err := git(ctx, commonDir, commonDir, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	var trees []worktree
	for _, field := range strings.Split(string(out), "\x00") {
		if path, ok := strings.CutPrefix(field, "worktree "); ok {
			trees = append(trees, worktree{path: path})
		} else if field == "bare" && len(trees) > 0 {
			trees[len(trees)-1].bare = true
		}
	}
	if len(trees) == 0 {
		return nil, fmt.Errorf("Git didn't list any worktrees for %q", commonDir)
	}
	return trees, nil
}

func mainWorktree(ctx context.Context, root, commonDir string) (string, error) {
	// gitLocation has already resolved both paths. In an ordinary main
	// checkout this saves listing every linked worktree, reading config
	// and asking Git for the same two paths again on each hook invocation.
	if commonDir == filepath.Join(root, ".git") {
		return root, nil
	}
	// Most linked checkouts share MAIN/.git as well. Ask Git to confirm
	// the candidate rather than relying on its name. Separate metadata
	// directories, bare repositories and core.worktree still use the
	// general lookup below.
	if filepath.Base(commonDir) == ".git" {
		candidate := filepath.Dir(commonDir)
		mainRoot, mainCommon, err := gitLocation(ctx, candidate)
		if err == nil && mainRoot == candidate && mainCommon == commonDir {
			return mainRoot, nil
		}
	}
	trees, err := listWorktrees(ctx, commonDir)
	if err != nil {
		return "", err
	}
	if trees[0].bare {
		return "", nil
	}

	// Explicit core.worktree covers separate metadata directories whose first
	// worktree-list entry can be the Git directory itself.
	main := trees[0].path
	out, err := git(ctx, commonDir, commonDir, "config", "--path", "--get", "core.worktree")
	if err == nil {
		main = gitLine(out)
		if !filepath.IsAbs(main) {
			main = filepath.Join(commonDir, main)
		}
	} else if !exitCode(err, 1) {
		return "", err
	}
	mainRoot, mainCommon, err := gitLocation(ctx, main)
	if err == nil && mainCommon == commonDir {
		return mainRoot, nil
	}

	// The main checkout itself also has enough information when Git has no
	// reverse link from a separate metadata directory.
	gitDir, gitErr := worktreeGitDir(ctx, root)
	if gitErr == nil && gitDir == commonDir {
		return root, nil
	}
	return "", fmt.Errorf("cannot locate the main worktree for Git directory %q (Git reported %q)", commonDir, main)
}

func worktreeGitDir(ctx context.Context, root string) (string, error) {
	out, err := git(ctx, root, "", "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(gitLine(out))
}
