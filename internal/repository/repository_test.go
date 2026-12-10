package repository

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

type fixture struct {
	service *Repository
	base    string
	main    string
	task    string
	subdir  string
}

func newFixture(t *testing.T, initOptions ...string) fixture {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_COUNT", "0")

	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	main := filepath.Join(base, "main checkout")
	task := filepath.Join(base, "task checkout")
	runGit(t, base, append([]string{"init", "-q", "-b", "main"}, append(initOptions, main)...)...)
	runGit(t, main, "config", "user.name", "XcodeQueue Test")
	runGit(t, main, "config", "user.email", "xq@example.invalid")
	if err := os.Mkdir(filepath.Join(main, "Project"), 0700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(main, "Project", "source"), "base\n")
	runGit(t, main, "add", ".")
	runGit(t, main, "commit", "-qm", "base")
	runGit(t, main, "worktree", "add", "-qb", "task", task)
	service, err := New(filepath.Join(base, "state"), filepath.Join(base, "builders"))
	if err != nil {
		t.Fatal(err)
	}
	return fixture{service: service, base: base, main: main, task: task, subdir: filepath.Join(task, "Project")}
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSuffix(string(out), "\n")
}

func writeFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func discover(t *testing.T, service *Repository, cwd string) model.Location {
	t.Helper()
	loc, err := service.Discover(t.Context(), cwd)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func TestDedicatedSetupAndLocalPin(t *testing.T) {
	f := newFixture(t)
	main := discover(t, f.service, f.main)
	alias := filepath.Join(f.base, "task alias")
	if err := os.Symlink(f.task, alias); err != nil {
		t.Fatal(err)
	}
	loc := discover(t, f.service, filepath.Join(alias, "Project"))
	if loc.Repository != main.Repository || loc.Repository.MainWorktree != f.main ||
		loc.Worktree != f.task || loc.WorkingDir != "Project" || main.WorkingDir != "." {
		t.Fatalf("main = %+v, caller = %+v", main, loc)
	}
	if _, err := f.service.Discover(t.Context(), f.base); !errors.Is(err, ports.ErrNotRepository) {
		t.Fatalf("discover outside repo = %v", err)
	}
	if _, err := f.service.Registration(t.Context(), loc.Repository); !errors.Is(err, ports.ErrUnregistered) {
		t.Fatalf("registration before setup = %v", err)
	}

	local := filepath.Join(f.subdir, "local-only")
	writeFile(t, local, "local\n")
	runGit(t, f.task, "add", "Project/local-only")
	runGit(t, f.task, "commit", "-qm", "local commit")
	localSHA := runGit(t, f.task, "rev-parse", "HEAD")
	baseSHA := runGit(t, f.main, "rev-parse", "HEAD")
	source := filepath.Join(f.subdir, "source")
	writeFile(t, source, "staged edit\n")
	runGit(t, f.task, "add", "Project/source")
	writeFile(t, source, "unstaged edit\n")
	untracked := filepath.Join(f.subdir, "untracked")
	writeFile(t, untracked, "untracked edit\n")
	indexPath := runGit(t, f.task, "rev-parse", "--path-format=absolute", "--git-path", "index")
	indexBefore := readFile(t, indexPath)

	reg, err := f.service.Setup(t.Context(), loc.Repository, model.BuilderDedicated)
	if err != nil {
		t.Fatal(err)
	}
	wantPath := filepath.Join(f.base, "builders", loc.Repository.ID)
	if reg.Builder != (model.Builder{Mode: model.BuilderDedicated, Path: wantPath}) {
		t.Fatalf("builder = %+v", reg.Builder)
	}
	if got := runGit(t, reg.Builder.Path, "rev-parse", "HEAD"); got != baseSHA {
		t.Fatalf("initial builder HEAD = %s, want %s", got, baseSHA)
	}
	if again, err := f.service.Setup(t.Context(), main.Repository, model.BuilderDedicated); err != nil || again != reg {
		t.Fatalf("repeat setup = %+v, %v", again, err)
	}
	if registered, err := f.service.Registration(t.Context(), main.Repository); err != nil || registered != reg {
		t.Fatalf("read registration = %+v, %v", registered, err)
	}
	if got := strings.Count(runGit(t, f.main, "worktree", "list", "--porcelain"), "worktree "); got != 3 {
		t.Fatalf("worktree count = %d, want 3", got)
	}
	if _, err := f.service.Setup(t.Context(), loc.Repository, model.BuilderMain); !errors.Is(err, ports.ErrRegistrationConflict) {
		t.Fatalf("reverse mode setup = %v", err)
	}

	selection, err := f.service.ResolveSource(t.Context(), loc)
	wantSource := model.Source{Worktree: f.task, WorkingDir: "Project", Commit: localSHA, Branch: "task"}
	if err != nil || selection.Source != wantSource || !selection.HasExcluded {
		t.Fatalf("source = %+v, %v", selection, err)
	}
	for i := 0; i < 2; i++ {
		if err := f.service.Pin(t.Context(), loc.Repository, "job-1", localSHA); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.service.Pin(t.Context(), loc.Repository, "job-1", baseSHA); !errors.Is(err, ports.ErrPinConflict) {
		t.Fatalf("conflicting pin = %v", err)
	}
	if err := f.service.Unpin(t.Context(), loc.Repository, "job-1", baseSHA); !errors.Is(err, ports.ErrPinConflict) {
		t.Fatalf("conflicting unpin = %v", err)
	}
	if branch := runGit(t, f.task, "symbolic-ref", "--short", "HEAD"); branch != "task" {
		t.Fatalf("caller branch = %s", branch)
	}
	if !bytes.Equal(indexBefore, readFile(t, indexPath)) ||
		string(readFile(t, source)) != "unstaged edit\n" || string(readFile(t, untracked)) != "untracked edit\n" ||
		string(readFile(t, local)) != "local\n" {
		t.Fatal("repository operations changed the caller index or working files")
	}

	runGit(t, f.task, "update-ref", "refs/heads/task", baseSHA, localSHA)
	runGit(t, reg.Builder.Path, "checkout", "--detach", "refs/xcodequeue/jobs/job-1")
	if got := runGit(t, reg.Builder.Path, "rev-parse", "HEAD"); got != localSHA {
		t.Fatalf("pinned HEAD after task branch moved = %s, want %s", got, localSHA)
	}
	for i := 0; i < 2; i++ {
		if err := f.service.Unpin(t.Context(), loc.Repository, "job-1", localSHA); err != nil {
			t.Fatal(err)
		}
	}
	if got := runGit(t, f.main, "for-each-ref", "refs/xcodequeue/jobs/"); got != "" {
		t.Fatalf("job refs after unpin = %q", got)
	}
}

func TestMainRegistration(t *testing.T) {
	f := newFixture(t)
	loc := discover(t, f.service, f.subdir)
	mainFile := filepath.Join(f.main, "Project", "source")
	writeFile(t, mainFile, "user edits\n")
	before := runGit(t, f.main, "status", "--porcelain", "--branch")
	for i := 0; i < 2; i++ {
		reg, err := f.service.Setup(t.Context(), loc.Repository, model.BuilderMain)
		if err != nil || reg.Builder != (model.Builder{Mode: model.BuilderMain, Path: f.main}) {
			t.Fatalf("setup main = %+v, %v", reg, err)
		}
	}
	if got := runGit(t, f.main, "status", "--porcelain", "--branch"); got != before || string(readFile(t, mainFile)) != "user edits\n" {
		t.Fatalf("main checkout changed: %q, previously %q", got, before)
	}
	if _, err := f.service.Setup(t.Context(), loc.Repository, model.BuilderDedicated); !errors.Is(err, ports.ErrRegistrationConflict) {
		t.Fatalf("conflicting setup = %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.base, "builders")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("explicit main mode created a builder directory: %v", err)
	}
}

func TestConcurrentSetupSkipsLFSAndCheckoutHook(t *testing.T) {
	f := newFixture(t)
	pointer := "version https://git-lfs.github.com/spec/v1\noid sha256:" + strings.Repeat("a", 64) + "\nsize 12\n"
	writeFile(t, filepath.Join(f.main, ".gitattributes"), "*.lfs filter=lfs\n")
	writeFile(t, filepath.Join(f.main, "asset.lfs"), pointer)
	runGit(t, f.main, "add", ".")
	runGit(t, f.main, "commit", "-qm", "add pointer")
	runGit(t, f.main, "config", "filter.lfs.process", "exit 91")
	runGit(t, f.main, "config", "filter.lfs.smudge", "exit 92")
	runGit(t, f.main, "config", "filter.lfs.required", "true")
	hook := filepath.Join(f.main, ".git", "hooks", "post-checkout")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 93\n"), 0700); err != nil {
		t.Fatal(err)
	}

	repo := discover(t, f.service, f.task).Repository
	type result struct {
		reg model.Registration
		err error
	}
	start := make(chan struct{})
	results := make(chan result, 4)
	for range cap(results) {
		go func() {
			<-start
			reg, err := f.service.Setup(t.Context(), repo, model.BuilderDedicated)
			results <- result{reg, err}
		}()
	}
	close(start)
	for range cap(results) {
		res := <-results
		if res.err != nil {
			t.Error(res.err)
			continue
		}
		if got := string(readFile(t, filepath.Join(res.reg.Builder.Path, "asset.lfs"))); got != pointer {
			t.Errorf("builder asset = %q, want committed pointer", got)
		}
	}
	if got := strings.Count(runGit(t, f.main, "worktree", "list", "--porcelain"), "worktree "); got != 3 {
		t.Fatalf("worktree count = %d, want 3", got)
	}
}

func TestInterruptedSetupPreservesOccupiedPath(t *testing.T) {
	f := newFixture(t)
	repo := discover(t, f.service, f.task).Repository
	reg, err := f.service.expectedRegistration(repo, model.BuilderDedicated)
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{repo.StateDir, reg.Builder.Path} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	sentinel := filepath.Join(reg.Builder.Path, "user-file")
	writeFile(t, sentinel, "preserve\n")
	if err := writeRegistration(registrationRecord{Version: 1, Registration: reg, Pending: true}); err != nil {
		t.Fatal(err)
	}
	for _, attempt := range []func() error{
		func() error { _, err := f.service.Registration(t.Context(), repo); return err },
		func() error { _, err := f.service.Setup(t.Context(), repo, model.BuilderDedicated); return err },
	} {
		if err := attempt(); err == nil || !strings.Contains(err.Error(), reg.Builder.Path) || !strings.Contains(err.Error(), repo.StateDir) {
			t.Fatalf("partial setup should report both paths: %v", err)
		}
	}
	if got := string(readFile(t, sentinel)); got != "preserve\n" {
		t.Fatalf("user file = %q", got)
	}
}

func TestDetachedSourceAndSHA256Pin(t *testing.T) {
	f := newFixture(t, "--object-format=sha256")
	runGit(t, f.task, "switch", "--detach")
	loc := discover(t, f.service, f.subdir)
	source, err := f.service.ResolveSource(t.Context(), loc)
	if err != nil || source.Source.Branch != "" || len(source.Source.Commit) != 64 || source.HasExcluded {
		t.Fatalf("detached source = %+v, %v", source, err)
	}
	if err := f.service.Pin(t.Context(), loc.Repository, "sha256", source.Source.Commit); err != nil {
		t.Fatal(err)
	}
	if err := f.service.Unpin(t.Context(), loc.Repository, "sha256", source.Source.Commit); err != nil {
		t.Fatal(err)
	}
}

func TestRegistrationRejectsAnotherWorktreesGitMetadata(t *testing.T) {
	f := newFixture(t)
	repo := discover(t, f.service, f.task).Repository
	reg, err := f.service.Setup(t.Context(), repo, model.BuilderDedicated)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(reg.Builder.Path, ".git"), string(readFile(t, filepath.Join(f.task, ".git"))))
	_, err = f.service.Registration(t.Context(), repo)
	if err == nil || !strings.Contains(err.Error(), f.task) {
		t.Fatalf("registration using another worktree's Git file = %v", err)
	}
}
