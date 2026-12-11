package repository

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"xcodequeue/internal/assets"
	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

type snapshotEntry struct {
	mode string
	oid  string
}

var errSourceChanged = errors.New("source changed during snapshot capture; stop editing or running Git in this worktree and retry")

// ResolveSnapshot reads the caller's index for membership only. All tree
// entries are built from verified worktree bytes in a private index.
func (r *Repository) ResolveSnapshot(ctx context.Context, loc model.Location, builder model.Builder, includes []string) (selection model.SourceSelection, err error) {
	defer func() {
		if err != nil {
			err = fmt.Errorf("capture snapshot: %w", err)
		}
	}()
	dir := filepath.Join(loc.Worktree, loc.WorkingDir)
	root, common, err := gitLocation(ctx, dir)
	if err != nil {
		return selection, err
	}
	if root != loc.Worktree || common != loc.Repository.GitCommonDir {
		return selection, fmt.Errorf("source directory %q no longer belongs to the selected worktree", dir)
	}
	builderRoot, builderCommon, err := gitLocation(ctx, builder.Path)
	if err != nil {
		return selection, err
	}
	if builderRoot != builder.Path || builderCommon != common {
		return selection, errors.New("registered builder no longer belongs to the selected repository")
	}
	sourceInfo, err := os.Stat(root)
	if err != nil {
		return selection, err
	}
	builderInfo, err := os.Stat(builderRoot)
	if err != nil {
		return selection, err
	}
	if os.SameFile(sourceInfo, builderInfo) {
		return selection, ports.ErrSnapshotSourceBuilder
	}
	refs, err := snapshotConfig(ctx, builderRoot, "extensions.refStorage")
	if err != nil {
		return selection, err
	}
	if refs != "" && refs != "files" {
		return selection, fmt.Errorf("snapshot staging requires Git's files ref backend, found %q", refs)
	}

	head, err := snapshotHEAD(ctx, loc)
	if err != nil {
		return selection, err
	}
	index, paths, omitted, err := snapshotPaths(ctx, root, includes)
	if err != nil {
		return selection, err
	}
	tree, err := headEntries(ctx, root, head.Commit)
	if err != nil {
		return selection, err
	}
	pointers, err := assets.TreePointers(ctx, root, head.Commit)
	if err != nil {
		return selection, err
	}

	tmp, err := os.MkdirTemp(common, "xq-snapshot-*")
	if err != nil {
		return selection, err
	}
	defer os.RemoveAll(tmp)
	files, err := os.OpenRoot(root)
	if err != nil {
		return selection, err
	}
	defer files.Close()
	capture := snapshotCapture{root: files, oidLength: len(head.Commit)}
	manifest, err := captureSnapshot(ctx, capture, builderRoot, tmp, loc.WorkingDir, index, paths, tree, pointers)
	if err != nil {
		return selection, err
	}

	// Re-read every input, including names and modes, before pinning. This
	// detects observable edits during capture without locking the caller's Git.
	for _, name := range paths {
		entry, err := capture.verify(ctx, name, index[name])
		if err != nil {
			return selection, fmt.Errorf("verify %q: %w", name, err)
		}
		if entry != manifest.observed[name] {
			return selection, fmt.Errorf("%w: %q", errSourceChanged, name)
		}
	}
	rules, err := snapshotRulesFor(ctx, root, builderRoot, filepath.Join(tmp, "attributes"), paths)
	if err != nil {
		return selection, err
	}
	if !maps.Equal(rules, manifest.rules) {
		return selection, fmt.Errorf("%w: Git attributes or configuration", errSourceChanged)
	}

	// A fixed author and message plus HEAD's timestamp make the commit
	// deterministic even after a finished job's pin is released.
	parentTime, err := git(ctx, root, "", "show", "-s", "--no-show-signature", "--no-notes", "--format=%ct", head.Commit)
	if err != nil {
		return selection, err
	}
	date := "@" + gitLine(parentTime) + " +0000"
	env := []string{
		"GIT_AUTHOR_NAME=XcodeQueue", "GIT_AUTHOR_EMAIL=snapshot@xcodequeue.invalid", "GIT_AUTHOR_DATE=" + date,
		"GIT_COMMITTER_NAME=XcodeQueue", "GIT_COMMITTER_EMAIL=snapshot@xcodequeue.invalid", "GIT_COMMITTER_DATE=" + date,
	}
	out, err := runGitCommand(ctx, root, "", gitOptions{env: env, clearGitEnv: true}, "-c", "i18n.commitEncoding=UTF-8",
		"commit-tree", "--no-gpg-sign", "-m", "XcodeQueue worktree snapshot", "-p", head.Commit, manifest.tree)
	if err != nil {
		return selection, err
	}
	nowIndex, _, _, err := snapshotPaths(ctx, root, includes)
	if err != nil {
		return selection, err
	}
	if !maps.Equal(index, nowIndex) {
		return selection, errSourceChanged
	}
	nowHead, err := snapshotHEAD(ctx, loc)
	if err != nil {
		return selection, err
	}
	if nowHead != head {
		return selection, errSourceChanged
	}
	head.Commit = gitLine(out)
	return model.SourceSelection{Source: head, HasExcluded: omitted}, nil
}

func snapshotHEAD(ctx context.Context, loc model.Location) (model.Source, error) {
	source := model.Source{Worktree: loc.Worktree, WorkingDir: loc.WorkingDir}
	raw, err := git(ctx, loc.Worktree, "", "symbolic-ref", "--quiet", "HEAD")
	if err != nil && !exitCode(err, 1) {
		return source, err
	}
	if err == nil {
		ref := gitLine(raw)
		var ok bool
		source.Branch, ok = strings.CutPrefix(ref, "refs/heads/")
		if !ok {
			return source, fmt.Errorf("unexpected HEAD reference %q", ref)
		}
	}
	raw, err = git(ctx, loc.Worktree, "", "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return source, fmt.Errorf("resolve HEAD; create an initial commit before submitting: %w", err)
	}
	source.Commit = gitLine(raw)
	return source, nil
}

func snapshotPaths(ctx context.Context, root string, includes []string) (map[string]snapshotEntry, []string, bool, error) {
	raw, err := git(ctx, root, "", "-c", "core.fsmonitor=false", "ls-files", "-t", "--stage", "-z")
	if err != nil {
		return nil, nil, false, err
	}
	index := make(map[string]snapshotEntry)
	for _, record := range snapshotRecords(raw) {
		meta, name, ok := strings.Cut(record, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 4 || !isObjectID(fields[2]) || !validSnapshotPath(name) {
			return nil, nil, false, fmt.Errorf("invalid index entry for %q", name)
		}
		if fields[0] != "H" || fields[3] != "0" {
			return nil, nil, false, fmt.Errorf("cannot capture index entry %q with conflicts or skip-worktree flags", name)
		}
		index[name] = snapshotEntry{mode: fields[1], oid: fields[2]}
	}

	args := []string{"-c", "core.fsmonitor=false", "ls-files", "--others", "--exclude-standard", "-z"}
	if len(includes) == 0 {
		args = append(args, "--directory", "--no-empty-directory")
	}
	raw, err = git(ctx, root, "", args...)
	if err != nil {
		return nil, nil, false, err
	}
	others := make(map[string]bool)
	for _, name := range snapshotRecords(raw) {
		others[name] = true
	}

	paths := slices.Collect(maps.Keys(index))
	for _, name := range slices.Compact(slices.Sorted(slices.Values(includes))) {
		if !validSnapshotPath(name) || !others[name] {
			return nil, nil, false, fmt.Errorf("--include %q must name a nonignored untracked file or symlink relative to the worktree root", name)
		}
		delete(others, name)
		paths = append(paths, name)
	}
	slices.Sort(paths)
	return index, paths, len(others) > 0, nil
}

func validSnapshotPath(name string) bool {
	if name == "." || !filepath.IsLocal(name) || path.Clean(name) != name || filepath.VolumeName(name) != "" {
		return false
	}
	for component := range strings.SplitSeq(name, "/") {
		if strings.EqualFold(component, ".git") {
			return false
		}
	}
	return !strings.ContainsRune(name, 0)
}

func snapshotRecords(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
}

func headEntries(ctx context.Context, root, head string) (map[string]snapshotEntry, error) {
	raw, err := git(ctx, root, "", "ls-tree", "-r", "-z", head)
	if err != nil {
		return nil, err
	}
	entries := make(map[string]snapshotEntry)
	for _, record := range snapshotRecords(raw) {
		meta, name, ok := strings.Cut(record, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 || !isObjectID(fields[2]) || !validSnapshotPath(name) {
			return nil, fmt.Errorf("invalid HEAD tree entry for %q", name)
		}
		entries[name] = snapshotEntry{mode: fields[0], oid: fields[2]}
	}
	return entries, nil
}

type snapshotManifest struct {
	tree     string
	observed map[string]snapshotEntry
	rules    map[string]snapshotRule
}

func captureSnapshot(ctx context.Context, capture snapshotCapture, builder, temp, workingDir string, index map[string]snapshotEntry,
	paths []string, head map[string]snapshotEntry, pointers map[string]assets.PointerIdentity) (snapshotManifest, error) {
	manifest := snapshotManifest{observed: make(map[string]snapshotEntry, len(paths))}
	entries := make(map[string]snapshotEntry, len(paths))
	for name, entry := range head {
		if entry.mode == "160000" && index[name] != entry {
			return manifest, fmt.Errorf("submodule %q has a changed or removed gitlink; commit the change and use xq run without --snapshot", name)
		}
	}

	// Read .gitattributes from the same bytes that will go into the snapshot.
	// An unrelated untracked attributes file must not determine its checkout.
	attributeIndex := filepath.Join(temp, "attributes")
	for _, name := range paths {
		if !strings.EqualFold(path.Base(name), ".gitattributes") {
			continue
		}
		entry, err := capture.observe(ctx, name, false, false)
		if err != nil {
			return manifest, err
		}
		if err := capture.store(ctx, name, entry.entry, head[name], index[name]); err != nil {
			return manifest, err
		}
		if entry.entry.mode != "" {
			entries[name] = entry.entry
		}
	}
	if err := writeSnapshotIndex(ctx, capture.root.Name(), attributeIndex, entries); err != nil {
		return manifest, err
	}
	rules, err := snapshotRulesFor(ctx, capture.root.Name(), builder, attributeIndex, paths)
	if err != nil {
		return manifest, err
	}
	manifest.rules = rules

	for _, name := range paths {
		var captured, observed snapshotEntry
		switch {
		case index[name].mode == "160000":
			if index[name] != head[name] {
				return manifest, fmt.Errorf("submodule %q has a new or changed gitlink; commit the change and use xq run without --snapshot", name)
			}
			if err := capture.checkSubmodule(name); err != nil {
				return manifest, err
			}
			captured, observed = index[name], index[name]
		default:
			captured, observed, err = capture.capturePath(ctx, name, rules[name], head[name], index[name], pointers[name])
			if err != nil {
				return manifest, fmt.Errorf("%q: %w", name, err)
			}
			if index[name].mode == "" && captured.mode == "" {
				return manifest, fmt.Errorf("--include %q: %w", name, errSourceChanged)
			}
		}
		if strings.EqualFold(path.Base(name), ".gitattributes") && entries[name] != captured {
			return manifest, fmt.Errorf("%w: %q", errSourceChanged, name)
		}
		manifest.observed[name] = observed
		if captured.mode != "" {
			entries[name] = captured
		}
	}

	if workingDir != "." && !slices.ContainsFunc(paths, func(name string) bool {
		return entries[name].mode != "" && strings.HasPrefix(name, workingDir+"/")
	}) {
		return manifest, fmt.Errorf("current directory %q has no files in the snapshot", workingDir)
	}
	treeIndex := filepath.Join(temp, "tree-index")
	if err := writeSnapshotIndex(ctx, capture.root.Name(), treeIndex, entries); err != nil {
		return manifest, err
	}
	out, err := snapshotGit(ctx, capture.root.Name(), treeIndex, nil, "write-tree")
	if err != nil {
		return manifest, err
	}
	manifest.tree = gitLine(out)
	actual, err := assets.TreePointers(ctx, capture.root.Name(), manifest.tree)
	if err != nil {
		return manifest, err
	}
	for name, pointer := range actual {
		if pointer != pointers[name] {
			return manifest, fmt.Errorf("LFS pointer at %q is new or changed; commit it and use xq run without --snapshot", name)
		}
	}
	return manifest, nil
}

func writeSnapshotIndex(ctx context.Context, root, index string, entries map[string]snapshotEntry) error {
	var input bytes.Buffer
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		entry := entries[name]
		fmt.Fprintf(&input, "%s %s\t%s\x00", entry.mode, entry.oid, name)
	}
	_, err := snapshotGit(ctx, root, index, &input, "update-index", "-z", "--index-info")
	return err
}

func snapshotGit(ctx context.Context, dir, index string, input io.Reader, args ...string) ([]byte, error) {
	flags := []string{"-c", "core.fsmonitor=false", "-c", "core.splitIndex=false", "-c", "core.sparseCheckout=false", "-c", "index.sparse=false"}
	env := []string{"GIT_ALLOW_PROTOCOL=", "GIT_TERMINAL_PROMPT=0"}
	if index != "" {
		env = append(env, "GIT_INDEX_FILE="+index)
	}
	return runGitCommand(ctx, dir, "", gitOptions{input: input, env: env, clearGitEnv: true}, append(flags, args...)...)
}
