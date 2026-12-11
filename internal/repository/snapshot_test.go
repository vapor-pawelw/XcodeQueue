package repository

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"xcodequeue/internal/model"
)

func TestSnapshotCapturesWorktreeAndPreservesSplitIndex(t *testing.T) {
	f := newFixture(t)
	writeFile(t, filepath.Join(f.subdir, "delete"), "tracked\n")
	writeFile(t, filepath.Join(f.subdir, "untrack"), "tracked\n")
	writeFile(t, filepath.Join(f.task, ".gitignore"), "private\n")
	runGit(t, f.task, "add", ".")
	runGit(t, f.task, "commit", "-qm", "more paths")
	base := runGit(t, f.task, "rev-parse", "HEAD")
	loc := discover(t, f.service, f.subdir)
	reg, err := f.service.Setup(t.Context(), loc.Repository, model.BuilderDedicated)
	if err != nil {
		t.Fatal(err)
	}
	builder := reg.Builder
	clean, err := f.service.ResolveSnapshot(t.Context(), loc, builder, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := runGit(t, f.task, "rev-parse", clean.Source.Commit+"^{tree}"); got != runGit(t, f.task, "rev-parse", "HEAD^{tree}") {
		t.Fatalf("clean source changed the tree: %s", got)
	}

	runGit(t, f.task, "update-index", "--split-index")
	writeFile(t, filepath.Join(f.subdir, "source"), "staged\n")
	writeFile(t, filepath.Join(f.subdir, "new"), "staged new\n")
	writeFile(t, filepath.Join(f.subdir, "staged-only"), "staged only\n")
	runGit(t, f.task, "add", "Project/source", "Project/new", "Project/staged-only")
	writeFile(t, filepath.Join(f.subdir, "source"), "unstaged\n")
	writeFile(t, filepath.Join(f.subdir, "new"), "unstaged new\n")
	if err := os.Chmod(filepath.Join(f.subdir, "source"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(f.subdir, "delete")); err != nil {
		t.Fatal(err)
	}
	runGit(t, f.task, "rm", "--cached", "Project/untrack")
	writeFile(t, filepath.Join(f.subdir, "extra\n:*"), "explicit\n")
	writeFile(t, filepath.Join(f.subdir, "other"), "excluded\n")
	writeFile(t, filepath.Join(f.subdir, "private"), "ignored\n")
	if err := os.Symlink("../unread-target", filepath.Join(f.subdir, "link")); err != nil {
		t.Fatal(err)
	}
	indexPath := runGit(t, f.task, "rev-parse", "--path-format=absolute", "--git-path", "index")
	splitBefore := runGit(t, f.task, "rev-parse", "--shared-index-path")
	if splitBefore == "" {
		t.Fatal("fixture does not have a split index")
	}
	stateBefore := runGit(t, f.task, "status", "--short", "--untracked-files=all")
	// Status may refresh the split index, so compare the bytes after reading it.
	indexBefore := readFile(t, indexPath)

	options := []string{"Project/extra\n:*", "Project/link"}
	got, err := f.service.ResolveSnapshot(t.Context(), loc, builder, options)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := f.service.ResolveSnapshot(t.Context(), loc, builder, []string{options[1], options[0]})
	if err != nil || replay != got {
		t.Fatalf("replay = %+v, %v, want %+v", replay, err, got)
	}
	commit := got.Source.Commit
	if got.Source.Branch != "task" || got.Source.WorkingDir != "Project" || !got.HasExcluded ||
		runGit(t, f.task, "rev-parse", commit+"^") != base {
		t.Fatalf("unexpected snapshot %+v, parent should be %s", got, base)
	}
	for name, want := range map[string]string{
		"source": "unstaged", "new": "unstaged new", "extra\n:*": "explicit", "link": "../unread-target", "staged-only": "staged only",
	} {
		if contents := runGit(t, f.task, "show", commit+":Project/"+name); contents != want {
			t.Errorf("%s contents = %q, want %q", name, contents, want)
		}
	}
	entries := runGit(t, f.task, "ls-tree", commit+":Project")
	if !strings.HasPrefix(entries, "100644 ") || !strings.Contains(entries, "100755 blob") || !strings.Contains(entries, "120000 blob") {
		t.Errorf("unexpected tree modes:\n%s", entries)
	}
	for _, name := range []string{"delete", "untrack", "other", "private"} {
		cmd := exec.Command("git", "-C", f.task, "cat-file", "-e", commit+":Project/"+name)
		if cmd.Run() == nil {
			t.Errorf("snapshot includes %s", name)
		}
	}
	for _, name := range []string{"Project/private", "../private", "Project", "Project/source", ".git"} {
		if _, err := f.service.ResolveSnapshot(t.Context(), loc, builder, []string{name}); err == nil || !strings.Contains(err.Error(), "nonignored untracked") {
			t.Errorf("--include %q: %v", name, err)
		}
	}
	if !bytes.Equal(indexBefore, readFile(t, indexPath)) ||
		runGit(t, f.task, "rev-parse", "--shared-index-path") != splitBefore ||
		runGit(t, f.task, "rev-parse", "HEAD") != base ||
		runGit(t, f.task, "symbolic-ref", "HEAD") != "refs/heads/task" ||
		runGit(t, f.task, "status", "--short", "--untracked-files=all") != stateBefore {
		t.Fatal("snapshot changed branch, HEAD, index or working files")
	}
}

func TestSnapshotRefusesConcurrentEdit(t *testing.T) {
	f := newFixture(t)
	loc := discover(t, f.service, f.subdir)
	builder := model.Builder{Path: f.main}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(f.base, "git")
	script := "#!/bin/sh\nfor arg do\n  if [ \"$arg\" = write-tree ]; then\n    printf 'concurrent edit\\n' > \"$XQ_EDIT_PATH\"\n  fi\ndone\nexec \"$XQ_REAL_GIT\" \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XQ_REAL_GIT", gitPath)
	t.Setenv("XQ_EDIT_PATH", filepath.Join(f.subdir, "source"))
	t.Setenv("PATH", f.base+string(os.PathListSeparator)+os.Getenv("PATH"))
	if _, err := f.service.ResolveSnapshot(t.Context(), loc, builder, nil); !errors.Is(err, errSourceChanged) {
		t.Fatalf("capture after concurrent edit = %v", err)
	}
}

func TestSnapshotSHA256PreservesRawBytesAndDirectoryReplacement(t *testing.T) {
	f := newFixture(t, "--object-format=sha256")
	loc := discover(t, f.service, f.task)
	if err := os.RemoveAll(f.subdir); err != nil {
		t.Fatal(err)
	}
	writeFile(t, f.subdir, "raw\r\n")
	selection, err := f.service.ResolveSnapshot(t.Context(), loc, model.Builder{Path: f.main}, []string{"Project"})
	if err != nil {
		t.Fatal(err)
	}
	commit := selection.Source.Commit
	cmd := exec.Command("git", "-C", f.task, "show", commit+":Project")
	got, err := cmd.Output()
	if err != nil || len(commit) != 64 || string(got) != "raw\r\n" {
		t.Fatalf("snapshot %s: %q, %v", commit, got, err)
	}
}

func TestSnapshotHandlesLFSAndRefusesTransforms(t *testing.T) {
	f := newFixture(t)
	attrs := filepath.Join(f.task, ".gitattributes")
	writeFile(t, attrs, "*.bin filter=lfs -text\n* text=auto\n")
	payload := "materialized bytes\n"
	pointer := fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%x\nsize %d\n", sha256.Sum256([]byte(payload)), len(payload))
	lfs := filepath.Join(f.subdir, "asset.bin")
	writeFile(t, lfs, pointer)
	runGit(t, f.task, "add", ".")
	runGit(t, f.task, "commit", "-qm", "add LFS pointer")
	writeFile(t, lfs, payload)
	loc := discover(t, f.service, f.subdir)
	builder := model.Builder{Path: f.main}
	get := func() (model.SourceSelection, error) {
		return f.service.ResolveSnapshot(t.Context(), loc, builder, nil)
	}
	materialized, err := get()
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, lfs, pointer)
	if placeholder, err := get(); err != nil || placeholder != materialized {
		t.Fatalf("unchanged pointer: %+v, %v, want %+v", placeholder, err, materialized)
	}
	writeFile(t, lfs, "changed payload\n")
	if _, err := get(); err == nil || !strings.Contains(err.Error(), "changed Git LFS") {
		t.Fatalf("changed LFS payload: %v", err)
	}
	writeFile(t, lfs, payload)
	writeFile(t, filepath.Join(f.subdir, "source"), "line\r\n")
	if _, err := get(); err == nil || !strings.Contains(err.Error(), "line-ending conversion") {
		t.Fatalf("text conversion: %v", err)
	}

	// Captured rules come from worktree bytes. An unstaged filter definition
	// must be refused without executing the configured clean or smudge command.
	writeFile(t, filepath.Join(f.subdir, "source"), "new source\n")
	writeFile(t, attrs, "*.bin filter=lfs -text\nProject/source filter=fixture\n")
	for _, direction := range []string{"clean", "smudge"} {
		runGit(t, f.task, "config", "filter.fixture."+direction, "touch xq-filter-ran && cat")
	}
	if _, err := get(); err == nil || !strings.Contains(err.Error(), "filter=fixture") {
		t.Fatalf("custom filter: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.task, "xq-filter-ran")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("snapshot ran the external filter: %v", err)
	}
}

func TestSnapshotRejectsChangedOrPopulatedGitlinks(t *testing.T) {
	f := newFixture(t)
	base := runGit(t, f.task, "rev-parse", "HEAD")
	runGit(t, f.task, "update-index", "--add", "--cacheinfo", "160000,"+base+",dep")
	runGit(t, f.task, "commit", "-qm", "add gitlink")
	loc := discover(t, f.service, f.task)
	builder := model.Builder{Path: f.main}
	get := func() (model.SourceSelection, error) {
		return f.service.ResolveSnapshot(t.Context(), loc, builder, nil)
	}
	if _, err := get(); err != nil {
		t.Fatalf("unchanged uninitialized gitlink: %v", err)
	}
	if err := os.Mkdir(filepath.Join(f.task, "dep"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(f.task, "dep", "change"), "submodule contents\n")
	if _, err := get(); err == nil || !strings.Contains(err.Error(), "populated submodule") {
		t.Fatalf("populated gitlink: %v", err)
	}
	runGit(t, f.task, "rm", "--cached", "dep")
	if _, err := get(); err == nil || !strings.Contains(err.Error(), "changed or removed gitlink") {
		t.Fatalf("deleted gitlink: %v", err)
	}
}
