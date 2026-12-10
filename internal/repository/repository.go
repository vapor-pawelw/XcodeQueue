// Package repository discovers Git checkouts and manages queue registrations and refs.
package repository

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

type Repository struct {
	stateRoot   string
	builderRoot string
}

var _ ports.Repository = (*Repository)(nil)

// New accepts root overrides for isolated queues. Empty roots use the macOS
// defaults under ~/.local. Neither root needs to exist yet.
func New(stateRoot, builderRoot string) (*Repository, error) {
	if stateRoot == "" || builderRoot == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		if stateRoot == "" {
			stateRoot = filepath.Join(home, ".local", "state", "xcodequeue")
		}
		if builderRoot == "" {
			builderRoot = filepath.Join(home, ".local", "share", "xcodequeue", "builders")
		}
	}
	stateRoot, err := resolvePath(stateRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve state root: %w", err)
	}
	builderRoot, err = resolvePath(builderRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve builder root: %w", err)
	}
	return &Repository{stateRoot: stateRoot, builderRoot: builderRoot}, nil
}

// resolvePath canonicalizes an existing prefix without creating directories.
func resolvePath(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	_, err = os.Lstat(path)
	if err == nil {
		return filepath.EvalSymlinks(path)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	parent, err := resolvePath(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(path)), nil
}

func repositoryID(commonDir string) string {
	digest := sha256.Sum256([]byte(commonDir))
	return hex.EncodeToString(digest[:])
}

func (r *Repository) Discover(ctx context.Context, cwd string) (model.Location, error) {
	cwd, err := filepath.Abs(cwd)
	if err != nil {
		return model.Location{}, err
	}
	cwd, err = filepath.EvalSymlinks(cwd)
	if err != nil {
		return model.Location{}, err
	}
	root, commonDir, err := gitLocation(ctx, cwd)
	if err != nil {
		return model.Location{}, err
	}
	main, err := mainWorktree(ctx, root, commonDir)
	if err != nil {
		return model.Location{}, err
	}
	relative, err := filepath.Rel(root, cwd)
	if err != nil || !within(root, cwd) {
		return model.Location{}, fmt.Errorf("caller directory %q is outside worktree %q", cwd, root)
	}
	id := repositoryID(commonDir)
	return model.Location{
		Repository: model.Repository{ID: id, GitCommonDir: commonDir, MainWorktree: main, StateDir: filepath.Join(r.stateRoot, id)},
		Worktree:   root,
		WorkingDir: filepath.ToSlash(relative),
	}, nil
}

func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (r *Repository) ResolveSource(ctx context.Context, loc model.Location) (model.SourceSelection, error) {
	dir := filepath.Join(loc.Worktree, filepath.FromSlash(loc.WorkingDir))
	root, commonDir, err := gitLocation(ctx, dir)
	if err != nil {
		return model.SourceSelection{}, err
	}
	if root != loc.Worktree || commonDir != loc.Repository.GitCommonDir {
		return model.SourceSelection{}, fmt.Errorf("source directory %q no longer belongs to worktree %q", dir, loc.Worktree)
	}
	out, err := git(ctx, dir, "", "-c", "core.fsmonitor=false", "status", "--porcelain=v2",
		"--branch", "-z", "--untracked-files=normal", "--ignore-submodules=none")
	if err != nil {
		return model.SourceSelection{}, err
	}
	selection := model.SourceSelection{
		Source: model.Source{Worktree: loc.Worktree, WorkingDir: loc.WorkingDir},
	}
	for _, entry := range strings.Split(string(out), "\x00") {
		switch {
		case strings.HasPrefix(entry, "# branch.oid "):
			selection.Source.Commit = strings.TrimPrefix(entry, "# branch.oid ")
		case strings.HasPrefix(entry, "# branch.head "):
			selection.Source.Branch = strings.TrimPrefix(entry, "# branch.head ")
		case entry != "" && entry[0] != '#':
			selection.HasExcluded = true
		}
		// Once a change entry has been seen, subsequent records can include
		// arbitrary filenames (rename sources), rather than headers.
		if selection.HasExcluded {
			break
		}
	}
	if selection.Source.Branch == "(detached)" {
		// Git uses the same porcelain value for a branch literally named
		// "(detached)" and a detached checkout.
		if ref, err := git(ctx, dir, "", "symbolic-ref", "--quiet", "HEAD"); err == nil {
			if gitLine(ref) != "refs/heads/(detached)" {
				return model.SourceSelection{}, fmt.Errorf("HEAD in %q changed during source selection", dir)
			}
		} else if exitCode(err, 1) {
			selection.Source.Branch = ""
		} else {
			return model.SourceSelection{}, err
		}
	}
	if err := verifyCommit(ctx, commonDir, selection.Source.Commit); err != nil {
		return model.SourceSelection{}, fmt.Errorf("select HEAD in %q: %w", dir, err)
	}
	return selection, nil
}

func verifyCommit(ctx context.Context, commonDir, commit string) error {
	if commit == "(initial)" {
		return errors.New("HEAD is unborn; commit source before setting up or submitting")
	}
	if !isObjectID(commit) {
		return fmt.Errorf("%q is not a full Git object ID", commit)
	}
	out, err := git(ctx, commonDir, commonDir, "rev-parse", "--verify", "--end-of-options", commit+"^{commit}")
	if err != nil {
		return fmt.Errorf("verify commit %s: %w", commit, err)
	}
	if gitLine(out) != commit {
		return fmt.Errorf("%s does not identify a full commit object", commit)
	}
	return nil
}

func isObjectID(oid string) bool {
	if (len(oid) != 40 && len(oid) != 64) || strings.ToLower(oid) != oid {
		return false
	}
	_, err := hex.DecodeString(oid)
	return err == nil
}
