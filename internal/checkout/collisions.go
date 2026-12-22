package checkout

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"

	"xcodequeue/internal/worktreeid"
)

var errConflict = errors.New("checkout conflict")

// An index path is either a tracked entry or a directory containing tracked
// entries. Keeping both lets us distinguish directory-to-file transitions
// from overwrites of untracked directories.
type indexPaths map[string]bool

func (tree worktree) cleanIndex(ctx context.Context) (indexPaths, error) {
	list, err := tree.run(ctx, "ls-files", "-v", "-z")
	if err != nil {
		return nil, err
	}
	paths := make(indexPaths)
	for _, entry := range nulFields(list) {
		if !strings.HasPrefix(entry, "H ") {
			return nil, fmt.Errorf("cannot verify index entry %q (check for unmerged, assume-unchanged or skip-worktree entries)", entry)
		}
		name := entry[2:]
		paths[name] = false
		for dir := path.Dir(name); dir != "." && !paths[dir]; dir = path.Dir(dir) {
			paths[dir] = true
		}
	}
	if len(tree.env) != 0 {
		if err := tree.verifySnapshotIndex(ctx, "HEAD"); err != nil {
			return nil, err
		}
	}
	status, err := tree.trackedStatus(ctx)
	if err != nil {
		return nil, err
	}
	if first, _, _ := bytes.Cut(status, []byte{0}); len(first) != 0 {
		return nil, fmt.Errorf("%w: tracked changes at %q", errConflict, first)
	}
	return paths, nil
}

func (tree worktree) trackedStatus(ctx context.Context) ([]byte, error) {
	submodules := "--ignore-submodules=none"
	if len(tree.env) != 0 {
		// Snapshot verification checks gitlinks directly. Avoid running Git
		// with a nested repository's independent configuration.
		submodules = "--ignore-submodules=all"
	}
	return tree.run(ctx, "status", "--porcelain=v1", "-z", "--no-renames", "--untracked-files=no", submodules)
}

func (tree worktree) checkCollisions(ctx context.Context, index indexPaths, from, to string) error {
	diff, err := tree.run(ctx, "diff-tree", "--raw", "--no-commit-id", "--no-renames",
		"--ignore-submodules=none", "-r", "-z", from, to, "--")
	if err != nil {
		return err
	}
	fields := nulFields(diff)
	if len(fields)%2 != 0 {
		return fmt.Errorf("unexpected Git tree diff")
	}
	probe := collisionProbe{
		root: tree.path, index: index, directories: make(map[string]bool),
		snapshot: len(tree.env) != 0, diff: fields,
	}
	for i := 0; i < len(fields); i += 2 {
		if err := ctx.Err(); err != nil {
			return err
		}
		change, name := strings.Fields(fields[i]), fields[i+1]
		if len(change) != 5 || !fs.ValidPath(name) || name == "." {
			return fmt.Errorf("invalid Git tree diff entry for %q", name)
		}
		if change[0] == ":160000" {
			if err := probe.checkSubmodule(name); err != nil {
				return err
			}
		}
		if change[0] == ":000000" || (change[1] != "000000" && change[0][1:] != change[1]) {
			if err := probe.checkTarget(ctx, name, change[1]); err != nil {
				return err
			}
		}
	}
	return nil
}

type collisionProbe struct {
	root        string
	index       indexPaths
	directories map[string]bool
	snapshot    bool
	diff        []string
	renames     worktreeid.CaseFiles
}

func (probe collisionProbe) checkSubmodule(name string) error {
	entries, err := os.ReadDir(filepath.Join(probe.root, name))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return fmt.Errorf("%w: switching would change populated submodule %q", errConflict, name)
	}
	return nil
}

func (probe *collisionProbe) checkTarget(ctx context.Context, name, mode string) error {
	exists, err := probe.checkDirectory(path.Dir(name))
	if err != nil || !exists {
		return err
	}
	fullPath := filepath.Join(probe.root, name)
	info, err := os.Lstat(fullPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, tracked := probe.index[name]; !tracked && info.Mode().IsRegular() && strings.HasPrefix(mode, "100") {
		return probe.checkFileRename(name, info)
	}
	trackedPath, err := probe.trackedPath(name, info)
	if err != nil {
		return err
	}
	if trackedPath == "" {
		return untrackedCollision(name)
	}
	if !info.IsDir() {
		return nil
	}
	return filepath.WalkDir(filepath.Join(probe.root, trackedPath), func(current string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		relative, err := filepath.Rel(probe.root, current)
		if err != nil {
			return err
		}
		if _, tracked := probe.index[relative]; !tracked {
			return untrackedCollision(relative)
		}
		return nil
	})
}

func (probe *collisionProbe) checkDirectory(name string) (bool, error) {
	if name == "." {
		return true, nil
	}
	if isDir, checked := probe.directories[name]; checked {
		return isDir, nil
	}
	exists, err := probe.checkDirectory(path.Dir(name))
	if err != nil || !exists {
		return false, err
	}
	fullPath := filepath.Join(probe.root, name)
	info, err := os.Lstat(fullPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		probe.directories[name] = false
		return false, nil
	case err != nil:
		return false, err
	case !info.IsDir():
		trackedPath, err := probe.trackedPath(name, info)
		if err != nil {
			return false, err
		}
		if trackedPath == "" || probe.index[trackedPath] {
			return false, untrackedCollision(name)
		}
		// Git can replace a tracked file or symlink with a directory.
		probe.directories[name] = false
		return false, nil
	}
	if _, err := os.Lstat(filepath.Join(fullPath, ".git")); err == nil {
		return false, fmt.Errorf("%w: target path is within nested worktree %q", errConflict, name)
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	probe.directories[name] = true
	return true, nil
}

func (probe *collisionProbe) trackedPath(name string, info os.FileInfo) (string, error) {
	if _, tracked := probe.index[name]; tracked {
		return name, nil
	}
	if !probe.snapshot {
		return "", nil
	}
	root, err := os.OpenRoot(probe.root)
	if err != nil {
		return "", err
	}
	defer root.Close()
	actual, err := worktreeid.CaseAlias(root, name, info)
	if _, tracked := probe.index[actual]; tracked {
		return actual, err
	}
	return "", err
}

// A clean index can include this file under a different spelling. Only
// consider an actual removal and addition in the no-renames diff. Adding a
// second spelling while retaining the first is still a conflict.
func (probe *collisionProbe) checkFileRename(name string, info os.FileInfo) error {
	if probe.renames == nil {
		var added, removed []string
		for i := 0; i < len(probe.diff); i += 2 {
			header, file := probe.diff[i], probe.diff[i+1]
			switch {
			case strings.HasSuffix(header, " A"):
				added = append(added, file)
			case strings.HasSuffix(header, " D"):
				removed = append(removed, file)
			}
		}
		probe.renames = worktreeid.PairCaseFiles(added, removed)
	}
	if dir, tracked := probe.index[probe.renames[name]]; !tracked || dir {
		return untrackedCollision(name)
	}
	root, err := os.OpenRoot(probe.root)
	if err != nil {
		return err
	}
	defer root.Close()
	same, err := probe.renames.SameEntry(root, name, info)
	if err != nil {
		return err
	}
	if !same {
		return untrackedCollision(name)
	}
	return nil
}

func untrackedCollision(path string) error {
	return fmt.Errorf("%w: untracked path %q would be overwritten", errConflict, path)
}

func nulFields(out []byte) []string {
	if len(out) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
}
