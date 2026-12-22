package checkout

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"xcodequeue/internal/assets"
	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

const fixturePointer = "version https://git-lfs.github.com/spec/v1\n" +
	"oid sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855\nsize 0\n"

func TestCheckoutRoundTrip(t *testing.T) {
	for _, mode := range []model.BuilderMode{model.BuilderMain, model.BuilderDedicated} {
		t.Run(string(mode), func(t *testing.T) {
			f := newFixture(t, mode)
			writeFile(t, f.builder.Path, "nested/sibling.txt", "local sibling")
			writeFile(t, f.builder.Path, "unrelated.txt", "unrelated")
			before := git(t, f.builder.Path, "rev-parse", "HEAD")

			// A caller's Git environment must never redirect commands to the task.
			t.Setenv("GIT_DIR", git(t, f.task, "rev-parse", "--absolute-git-dir"))
			t.Setenv("GIT_WORK_TREE", f.task)
			saved := f.preflight(t)
			if saved.Commit != before || saved.BranchRef != f.originalRef {
				t.Fatalf("preflight saved %+v, want %s at %s", saved, f.originalRef, before)
			}
			if actual := fixtureHead(t, f.builder.Path); actual != saved {
				t.Fatalf("preflight changed checkout to %+v", actual)
			}
			if err := f.checkout.Stage(t.Context(), f.builder, f.target, saved); err != nil {
				t.Fatal(err)
			}
			if actual := fixtureHead(t, f.builder.Path); actual != (model.SavedCheckout{Commit: f.target}) {
				t.Fatalf("staging produced %+v", actual)
			}
			assertFile(t, f.builder.Path, "base.txt", "staged")
			assertFile(t, f.builder.Path, "replace-dir", "now a file")
			writeFile(t, f.builder.Path, "generated.tmp", "build output")

			for i := 0; i < 2; i++ {
				if err := f.checkout.Restore(t.Context(), f.builder, f.target, saved); err != nil {
					t.Fatal(err)
				}
				if actual := fixtureHead(t, f.builder.Path); actual != saved {
					t.Fatalf("restoration produced %+v", actual)
				}
			}
			assertFile(t, f.builder.Path, "base.txt", "original")
			assertFile(t, f.builder.Path, "replace-dir/tracked.txt", "tracked child")
			assertFile(t, f.builder.Path, "unrelated.txt", "unrelated")
			assertFile(t, f.builder.Path, "nested/sibling.txt", "local sibling")
			assertFile(t, f.builder.Path, "generated.tmp", "build output")
			f.assertTaskUnchanged(t)
		})
	}
}

func TestPreflightAndStageRejectConflicts(t *testing.T) {
	for _, tc := range []struct {
		name string
		path string
		edit func(*testing.T, string, string)
	}{
		{"staged change", "base.txt", func(t *testing.T, root, name string) {
			writeFile(t, root, name, "staged user edit")
			git(t, root, "add", "--", name)
		}},
		{"unstaged change", "base.txt", func(t *testing.T, root, name string) {
			writeFile(t, root, name, "unstaged user edit")
		}},
		{"untracked file", "staged-only.txt", writeUserFile},
		{"ignored file", "ignored.txt", writeUserFile},
		{"ignored child of replaced directory", "replace-dir/generated.tmp", writeUserFile},
		{"untracked parent file", "nested", writeUserFile},
		{"untracked symlink parent", "nested", func(t *testing.T, root, name string) {
			if err := os.Symlink(t.TempDir(), filepath.Join(root, name)); err != nil {
				t.Fatal(err)
			}
		}},
		{"untracked empty directory", "staged-only.txt", func(t *testing.T, root, name string) {
			if err := os.Mkdir(filepath.Join(root, name), 0755); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, model.BuilderMain)
			saved := f.preflight(t)
			tc.edit(t, f.builder.Path, tc.path)
			before := captureBuilder(t, f.builder.Path, tc.path)
			_, err := f.checkout.Preflight(t.Context(), f.builder, f.target)
			assertError(t, err, ports.ErrBuilderBusy, tc.path)
			err = f.checkout.Stage(t.Context(), f.builder, f.target, saved)
			assertError(t, err, ports.ErrBuilderBusy, tc.path)
			if got := captureBuilder(t, f.builder.Path, tc.path); got != before {
				t.Fatalf("stage changed builder: got %+v, want %+v", got, before)
			}
			f.assertTaskUnchanged(t)
		})
	}
}

func TestCheckoutCaseOnlyRenames(t *testing.T) {
	const oldAsset = "Icons.xcassets/giftCoin.imageset/Contents.json"
	const newAsset = "Icons.xcassets/GiftCoin.imageset/Contents.json"
	for _, sibling := range []bool{false, true} {
		t.Run(fmt.Sprintf("untracked-sibling=%t", sibling), func(t *testing.T) {
			f := newFixture(t, model.BuilderDedicated)
			writeFile(t, f.builder.Path, oldAsset, "original asset")
			writeFile(t, f.builder.Path, "Header.h", "original header")
			git(t, f.builder.Path, "add", "--", oldAsset, "Header.h")
			git(t, f.builder.Path, "commit", "-qm", "builder inputs")
			if sibling {
				// Git can retain the original directory spelling through a
				// switch when there are generated files in that directory.
				writeFile(t, f.builder.Path, "Icons.xcassets/giftCoin.imageset/local.tmp", "keep")
			}
			writeFile(t, f.task, newAsset, "new asset")
			writeFile(t, f.task, "header.h", "new header")
			git(t, f.task, "add", "--", newAsset, "header.h")
			git(t, f.task, "commit", "-qm", "new spelling")
			f.target = git(t, f.task, "rev-parse", "HEAD")

			saved := f.stage(t)
			assertFile(t, f.builder.Path, newAsset, "new asset")
			assertFile(t, f.builder.Path, "header.h", "new header")
			if err := f.checkout.Restore(t.Context(), f.builder, f.target, saved); err != nil {
				t.Fatal(err)
			}
			if got := fixtureHead(t, f.builder.Path); got != saved {
				t.Fatalf("restored checkout = %+v, want %+v", got, saved)
			}
			assertFile(t, f.builder.Path, oldAsset, "original asset")
			assertFile(t, f.builder.Path, "Header.h", "original header")
			if sibling {
				assertFile(t, f.builder.Path, "Icons.xcassets/giftCoin.imageset/local.tmp", "keep")
			}
			f.assertTaskUnchanged(t)
		})
	}
}

func TestCheckoutRejectsSecondSpellingOfRetainedFile(t *testing.T) {
	f := newFixture(t, model.BuilderDedicated)
	if _, err := os.Lstat(filepath.Join(f.builder.Path, "BASE.txt")); errors.Is(err, os.ErrNotExist) {
		t.Skip("case-sensitive checkout")
	}
	// Construct a tree carrying both spellings without checking it out.
	blob := git(t, f.task, "rev-parse", "HEAD:staged-only.txt")
	git(t, f.task, "-c", "core.ignorecase=false", "update-index", "--add", "--cacheinfo", "100644", blob, "BASE.txt")
	git(t, f.task, "commit", "-qm", "retain base.txt and add BASE.txt")
	target := git(t, f.task, "rev-parse", "HEAD")
	before := captureBuilder(t, f.builder.Path, "base.txt")
	_, err := f.checkout.Preflight(t.Context(), f.builder, target)
	assertError(t, err, ports.ErrBuilderBusy, "BASE.txt")
	if got := captureBuilder(t, f.builder.Path, "base.txt"); got != before {
		t.Fatalf("changed builder: got %+v, want %+v", got, before)
	}
}

func TestRestoreBlocksMovedBranch(t *testing.T) {
	f := newFixture(t, model.BuilderMain)
	saved := f.stage(t)
	git(t, f.builder.Path, "update-ref", saved.BranchRef, f.target, saved.Commit)

	assertError(t, f.checkout.Restore(t.Context(), f.builder, f.target, saved), ports.ErrCheckoutUnsafe, "moved")
	if actual := fixtureHead(t, f.builder.Path); actual != (model.SavedCheckout{Commit: f.target}) {
		t.Fatalf("restore changed checkout to %+v", actual)
	}
	if actual := git(t, f.builder.Path, "rev-parse", saved.BranchRef); actual != f.target {
		t.Fatalf("restore rewrote %s to %s", saved.BranchRef, actual)
	}
	f.assertTaskUnchanged(t)
}

func TestStageBlocksChangedCheckout(t *testing.T) {
	f := newFixture(t, model.BuilderMain)
	saved := f.preflight(t)
	git(t, f.main, "switch", "-qc", "user-branch")
	current := fixtureHead(t, f.main)

	assertError(t, f.checkout.Stage(t.Context(), f.builder, f.target, saved), ports.ErrCheckoutUnsafe, "since preflight")
	assertError(t, f.checkout.Restore(t.Context(), f.builder, f.target, saved), ports.ErrCheckoutUnsafe, "unexpected checkout")
	if actual := fixtureHead(t, f.main); actual != current {
		t.Fatalf("checkout was switched to %+v", actual)
	}
	f.assertTaskUnchanged(t)
}

func TestRestorePreservesChanges(t *testing.T) {
	for _, name := range []string{"base.txt", "restore-only.txt"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, model.BuilderDedicated)
			saved := f.stage(t)
			writeUserFile(t, f.builder.Path, name)
			before := captureBuilder(t, f.builder.Path, name)

			assertError(t, f.checkout.Restore(t.Context(), f.builder, f.target, saved), ports.ErrCheckoutUnsafe, name)
			if got := captureBuilder(t, f.builder.Path, name); got != before {
				t.Fatalf("restore changed builder: got %+v, want %+v", got, before)
			}
			f.assertTaskUnchanged(t)
		})
	}
}

func TestRestoreAfterLFSPreflight(t *testing.T) {
	const name = "Vendor/asset.bin"
	const payload = "vendor payload\n"
	for _, tc := range []struct {
		name string
		mode model.BuilderMode
		edit bool
	}{
		{"dedicated", model.BuilderDedicated, false},
		{"main", model.BuilderMain, false},
		{"modified", model.BuilderMain, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, tc.mode)
			oid := fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))
			pointer := fmt.Sprintf("version https://git-lfs.github.com/spec/v1\noid sha256:%s\nsize %d\n", oid, len(payload))
			writeFile(t, f.task, name, pointer)
			git(t, f.task, "add", "--", name)
			git(t, f.task, "commit", "-qm", "add Vendor asset")
			f.target = git(t, f.task, "rev-parse", "HEAD")
			common := git(t, f.main, "rev-parse", "--absolute-git-dir")
			writeFile(t, common, filepath.Join("lfs", "objects", oid[:2], oid[2:4], oid), payload)
			saved := f.stage(t)
			request := ports.AssetRequest{
				Registration: model.Registration{Repository: model.Repository{GitCommonDir: common}, Builder: f.builder},
				Commit:       f.target, RequiredPaths: []string{name},
			}
			if _, err := (assets.Materializer{}).Materialize(t.Context(), request); err != nil {
				t.Fatal(err)
			}
			assertFile(t, f.builder.Path, name, payload)
			if status := git(t, f.builder.Path, "status", "--short"); status != " M "+name {
				t.Fatalf("expected an unstaged LFS payload, found %q", status)
			}
			if tc.edit {
				writeFile(t, f.builder.Path, name, "V"+payload[1:])
				before := captureBuilder(t, f.builder.Path, name)
				assertError(t, f.checkout.Restore(t.Context(), f.builder, f.target, saved), ports.ErrCheckoutUnsafe, name)
				if got := captureBuilder(t, f.builder.Path, name); got != before {
					t.Fatalf("restore changed an edited payload: got %+v, want %+v", got, before)
				}
			} else {
				if err := f.checkout.Restore(t.Context(), f.builder, f.target, saved); err != nil {
					t.Fatal(err)
				}
				if got := fixtureHead(t, f.builder.Path); got != saved {
					t.Fatalf("builder ended at %+v, want %+v", got, saved)
				}
				if _, err := os.Lstat(filepath.Join(f.builder.Path, name)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("job-only Vendor path remains: %v", err)
				}
			}
			assertFile(t, f.task, name, pointer)
			f.assertTaskUnchanged(t)
		})
	}
}

func TestFailedStageRecovery(t *testing.T) {
	t.Run("Git refuses switch before writing", func(t *testing.T) {
		f := newFixture(t, model.BuilderMain)
		saved := f.preflight(t)
		writeFile(t, f.main, ".git/index.lock", "other git operation")
		assertError(t, f.checkout.Stage(t.Context(), f.builder, f.target, saved), ports.ErrCheckoutUnsafe, "index.lock")
		assertError(t, f.checkout.Restore(t.Context(), f.builder, f.target, saved), ports.ErrCheckoutUnsafe, "index.lock")
		assertFile(t, f.main, ".git/index.lock", "other git operation")
		if err := os.Remove(filepath.Join(f.main, ".git/index.lock")); err != nil {
			t.Fatal(err)
		}
		if err := f.checkout.Restore(t.Context(), f.builder, f.target, saved); err != nil {
			t.Fatal(err)
		}
		if actual := fixtureHead(t, f.builder.Path); actual != saved {
			t.Fatalf("recovery changed checkout to %+v", actual)
		}
		f.assertTaskUnchanged(t)
	})
	t.Run("smudge failure after tracked files changed", func(t *testing.T) {
		f := newFixture(t, model.BuilderDedicated)
		git(t, f.main, "config", "filter.xq-fixture.smudge", "exit 77")
		git(t, f.main, "config", "filter.xq-fixture.required", "true")
		saved := f.preflight(t)
		err := f.checkout.Stage(t.Context(), f.builder, f.target, saved)
		if err == nil || !strings.Contains(err.Error(), "zz-asset.dat") {
			t.Fatalf("stage error = %v, want filter failure for zz-asset.dat", err)
		}
		assertFile(t, f.builder.Path, "base.txt", "staged")
		before := captureBuilder(t, f.builder.Path, "base.txt")
		assertError(t, f.checkout.Restore(t.Context(), f.builder, f.target, saved), ports.ErrCheckoutUnsafe, "tracked changes")
		if got := captureBuilder(t, f.builder.Path, "base.txt"); got != before {
			t.Fatalf("restore rewrote partial checkout: got %+v, want %+v", got, before)
		}
		f.assertTaskUnchanged(t)
	})
}

func TestCancellationBeforeBuildRestoresCheckout(t *testing.T) {
	f := newFixture(t, model.BuilderMain)
	git(t, f.main, "config", "filter.xq-fixture.smudge", `test "$GIT_LFS_SKIP_SMUDGE" = 1 && cat`)
	git(t, f.main, "config", "filter.xq-fixture.required", "true")
	saved := f.preflight(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := f.checkout.Stage(ctx, f.builder, f.target, saved); err != nil {
		t.Fatal(err)
	}
	assertFile(t, f.builder.Path, "zz-asset.dat", fixturePointer)
	cancel()
	if err := f.checkout.Stage(ctx, f.builder, f.target, saved); !errors.Is(err, context.Canceled) {
		t.Fatalf("stage error = %v, want cancellation", err)
	}
	if err := f.checkout.Restore(t.Context(), f.builder, f.target, saved); err != nil {
		t.Fatal(err)
	}
	if actual := fixtureHead(t, f.builder.Path); actual != saved {
		t.Fatalf("restoration produced %+v", actual)
	}
	f.assertTaskUnchanged(t)
}

type fixture struct {
	main        string
	task        string
	target      string
	builder     model.Builder
	originalRef string
	checkout    *Git
}

func newFixture(t *testing.T, mode model.BuilderMode) fixture {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", root)
	f := fixture{main: filepath.Join(root, "main"), task: filepath.Join(root, "task"), checkout: New()}
	git(t, root, "init", "-q", "-b", "main", f.main)
	git(t, f.main, "config", "user.email", "checkout@example.invalid")
	git(t, f.main, "config", "user.name", "Checkout Fixture")
	git(t, f.main, "config", "core.autocrlf", "false")
	git(t, f.main, "config", "filter.xq-fixture.clean", "cat")
	writeFile(t, f.main, "base.txt", "original")
	writeFile(t, f.main, ".gitignore", "ignored.txt\nrestore-only.txt\n*.tmp\n")
	writeFile(t, f.main, ".gitattributes", "zz-asset.dat filter=xq-fixture\n")
	writeFile(t, f.main, "replace-dir/tracked.txt", "tracked child")
	writeFile(t, f.main, "restore-only.txt", "original restore path")
	git(t, f.main, "add", "-f", ".")
	git(t, f.main, "commit", "-qm", "original")
	git(t, f.main, "worktree", "add", "-qb", "task", f.task)
	writeFile(t, f.task, "base.txt", "staged")
	writeFile(t, f.task, "staged-only.txt", "new tracked file")
	writeFile(t, f.task, "nested/new.txt", "new nested file")
	writeFile(t, f.task, "ignored.txt", "now tracked")
	writeFile(t, f.task, "zz-asset.dat", fixturePointer)
	git(t, f.task, "rm", "-rq", "--", "replace-dir", "restore-only.txt")
	writeFile(t, f.task, "replace-dir", "now a file")
	git(t, f.task, "add", "-f", ".")
	git(t, f.task, "commit", "-qm", "local task commit")
	f.target = git(t, f.task, "rev-parse", "HEAD")
	writeFile(t, f.task, "base.txt", "task worktree edit")
	writeFile(t, f.task, "untracked.txt", "task worktree untracked")

	f.builder = model.Builder{Mode: mode, Path: f.main}
	f.originalRef = "refs/heads/main"
	if mode == model.BuilderDedicated {
		f.builder.Path = filepath.Join(root, "builder")
		f.originalRef = ""
		git(t, f.main, "worktree", "add", "-q", "--detach", f.builder.Path, "HEAD")
	}
	return f
}

func (f fixture) preflight(t *testing.T) model.SavedCheckout {
	t.Helper()
	saved, err := f.checkout.Preflight(t.Context(), f.builder, f.target)
	if err != nil {
		t.Fatal(err)
	}
	return saved
}

func (f fixture) stage(t *testing.T) model.SavedCheckout {
	t.Helper()
	saved := f.preflight(t)
	if err := f.checkout.Stage(t.Context(), f.builder, f.target, saved); err != nil {
		t.Fatal(err)
	}
	return saved
}

func (f fixture) assertTaskUnchanged(t *testing.T) {
	t.Helper()
	if actual := fixtureHead(t, f.task); actual != (model.SavedCheckout{BranchRef: "refs/heads/task", Commit: f.target}) {
		t.Fatalf("task worktree checkout is %+v", actual)
	}
	assertFile(t, f.task, "base.txt", "task worktree edit")
	assertFile(t, f.task, "untracked.txt", "task worktree untracked")
	if actual := git(t, f.task, "diff", "--cached", "--name-only"); actual != "" {
		t.Fatalf("task worktree index changed: %q", actual)
	}
}

func fixtureHead(t *testing.T, dir string) model.SavedCheckout {
	t.Helper()
	ref := git(t, dir, "rev-parse", "--symbolic-full-name", "HEAD")
	if ref == "HEAD" {
		ref = ""
	}
	return model.SavedCheckout{Commit: git(t, dir, "rev-parse", "HEAD"), BranchRef: ref}
}

type builderSnapshot struct {
	head   model.SavedCheckout
	index  string
	status string
	mode   os.FileMode
	data   string
}

func captureBuilder(t *testing.T, dir, name string) builderSnapshot {
	t.Helper()
	info, err := os.Lstat(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	indexPath := git(t, dir, "rev-parse", "--path-format=absolute", "--git-path", "index")
	index, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := builderSnapshot{
		head:   fixtureHead(t, dir),
		index:  string(index),
		status: git(t, dir, "--no-optional-locks", "status", "--porcelain", "--ignored", "-z"),
		mode:   info.Mode(),
	}
	switch {
	case info.Mode().IsRegular():
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		snapshot.data = string(data)
	case info.Mode()&os.ModeSymlink != 0:
		snapshot.data, err = os.Readlink(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
	}
	return snapshot
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "GIT_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSuffix(string(out), "\n")
}

func writeUserFile(t *testing.T, root, name string) {
	t.Helper()
	writeFile(t, root, name, "user content")
}

func writeFile(t *testing.T, root, name, content string) {
	t.Helper()
	file := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

func assertFile(t *testing.T, root, name, content string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(root, name))
	if err != nil || string(got) != content {
		t.Fatalf("read %q: got %q with error %v, want %q", name, got, err, content)
	}
}

func assertError(t *testing.T, err, kind error, detail string) {
	t.Helper()
	if !errors.Is(err, kind) || !strings.Contains(err.Error(), detail) {
		t.Fatalf("error = %v, want %v with detail %q", err, kind, detail)
	}
}
