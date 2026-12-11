package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
	"xcodequeue/internal/repository"
	"xcodequeue/internal/store"
)

type result struct {
	code           int
	stdout, stderr string
}

func invoke(ctx context.Context, cli *CLI, cwd string, args ...string) result {
	var stdout, stderr bytes.Buffer
	code := cli.Run(ctx, cwd, args, &stdout, &stderr)
	return result{code, stdout.String(), stderr.String()}
}

type fakeWorker struct {
	activations atomic.Int32
	recoveries  atomic.Int32
	activateErr error
	recoverErr  error
}

func (w *fakeWorker) Activate(_ context.Context, _ model.Registration) error {
	w.activations.Add(1)
	return w.activateErr
}

func (w *fakeWorker) Recover(_ context.Context, _ model.Registration) error {
	w.recoveries.Add(1)
	return w.recoverErr
}

func (w *fakeWorker) UpgradeState(ctx context.Context, reg model.Registration, write func(context.Context) error) (error, error) {
	if err := write(ctx); err != nil {
		return nil, err
	}
	return w.Activate(ctx, reg), nil
}

type fakeLogs func(context.Context, ports.LogLocation, int) ([]byte, error)

func (f fakeLogs) Tail(ctx context.Context, loc ports.LogLocation, lines int) ([]byte, error) {
	return f(ctx, loc, lines)
}

type fixture struct {
	cli    *CLI
	worker *fakeWorker
	state  *store.Store
	root   string
	cwd    string
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	root := t.TempDir()
	cwd := filepath.Join(root, "source")
	git(t, root, "init", "-b", "main", cwd)
	if err := os.Mkdir(filepath.Join(cwd, "app"), 0755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(cwd, "app", "README"), "committed\n")
	git(t, cwd, "add", ".")
	git(t, cwd, "commit", "-m", "fixture")
	repo, err := repository.New(filepath.Join(root, "state"), filepath.Join(root, "builders"))
	if err != nil {
		t.Fatal(err)
	}
	loc, err := repo.Discover(t.Context(), cwd)
	if err != nil {
		t.Fatal(err)
	}
	state, err := store.New(loc.Repository.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	worker := &fakeWorker{}
	cli := New(repo, func(dir string) (ports.Store, error) { return store.New(dir) }, worker, nil)
	return fixture{cli: cli, worker: worker, state: state, root: root, cwd: cwd}
}

func (f fixture) mustRun(t *testing.T, args ...string) string {
	t.Helper()
	got := invoke(t.Context(), f.cli, f.cwd, args...)
	if got.code != 0 {
		t.Fatalf("%v: %+v", args, got)
	}
	return got.stdout
}

func gitCmd(t *testing.T, cwd string, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{
		"-c", "user.name=Queue Fixture",
		"-c", "user.email=fixture@example.invalid",
		"-c", "commit.gpgsign=false",
		"-c", "core.hooksPath=/dev/null",
	}, args...)...)
	cmd.Dir = cwd
	return cmd
}

func git(t *testing.T, cwd string, args ...string) string {
	t.Helper()
	out, err := gitCmd(t, cwd, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s (%v)", args, out, err)
	}
	return strings.TrimSpace(string(out))
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func checkPin(t *testing.T, cwd, id, wantCommit string) {
	t.Helper()
	ref := "refs/xcodequeue/jobs/" + id
	if wantCommit != "" {
		if got := git(t, cwd, "rev-parse", "--verify", ref); got != wantCommit {
			t.Fatalf("pin %s = %s, want %s", id, got, wantCommit)
		}
		return
	}
	err := gitCmd(t, cwd, "show-ref", "--verify", "--quiet", ref).Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("expected no pin for %s, got %v", id, err)
	}
}

func TestInitAndReadOnlyDiagnostics(t *testing.T) {
	f := newFixture(t)
	for _, test := range []struct {
		cwd, message, code string
	}{
		{f.root, "from a Git working directory", "not_repository"},
		{f.cwd, "Run xq init", "unregistered"},
	} {
		got := invoke(t.Context(), f.cli, test.cwd, "run", "--", "build")
		if got.code != 1 || got.stdout != "" || !strings.Contains(got.stderr, test.message) {
			t.Fatalf("run %q: %+v", test.cwd, got)
		}
		got = invoke(t.Context(), f.cli, test.cwd, "doctor", "--json")
		if got.code != 1 || !strings.Contains(got.stderr, test.message) ||
			!strings.Contains(got.stdout, `"code":"`+test.code+`"`) {
			t.Fatalf("doctor %q: %+v", test.cwd, got)
		}
	}
	if _, err := os.Stat(filepath.Join(f.root, "state")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("inspections created queue state: %v", err)
	}

	f.mustRun(t, "init")
	f.mustRun(t, "init")
	snap, err := f.state.Snapshot(t.Context())
	if err != nil || snap.Registration.Builder.Mode != model.BuilderDedicated {
		t.Fatalf("default setup: %+v, %v", snap, err)
	}
	got := invoke(t.Context(), f.cli, f.cwd, "init", "--use-main-worktree")
	if got.code != 1 || !strings.Contains(got.stderr, "use the existing dedicated builder") {
		t.Fatalf("changing builder: %+v", got)
	}
	out := f.mustRun(t, "doctor", "--json")
	if !strings.Contains(out, `"checkout_verified":true`) || !strings.Contains(out, `"diagnostics":[]`) {
		t.Fatalf("healthy doctor output %s", out)
	}
	out = f.mustRun(t, "status", "--json")
	if !strings.Contains(out, `"jobs":[]`) {
		t.Fatalf("empty status output %s", out)
	}
	if f.worker.activations.Load() != 0 || f.worker.recoveries.Load() != 0 {
		t.Fatal("init or inspection contacted the worker")
	}
}

func TestDirtySubmissionAndActivationRetry(t *testing.T) {
	f := newFixture(t)
	f.mustRun(t, "init", "--use-main-worktree")
	linked := filepath.Join(f.root, "task")
	git(t, f.cwd, "worktree", "add", "-b", "feature/local", linked)
	file := filepath.Join(linked, "app", "README")
	writeFile(t, file, "local-only commit\n")
	git(t, linked, "commit", "-am", "local commit")
	commit := git(t, linked, "rev-parse", "HEAD")
	writeFile(t, file, "staged change\n")
	git(t, linked, "add", ".")
	writeFile(t, file, "unstaged change\n")
	writeFile(t, filepath.Join(linked, "app", "untracked"), "untracked\n")

	candidates := []string{"candidate-1", "candidate-2", "candidate-3"}
	f.cli.candidateID = func() string {
		id := candidates[0]
		candidates = candidates[1:]
		return id
	}
	argv := []string{"xcodebuild", "test", "-scheme", "Team App", "", "--", "'literal'"}
	args := append([]string{"run", "--request-id", "retry", "--wait-timeout", "2m", "--run-timeout=5s", "--"}, argv...)
	cwd := filepath.Join(linked, "app")
	f.worker.activateErr = ports.ErrWorkerUnavailable
	got := invoke(t.Context(), f.cli, cwd, args...)
	if got.code != 1 || got.stdout != "job-1\n" || !strings.Contains(got.stderr, commit) ||
		!strings.Contains(got.stderr, "Uncommitted changes were excluded") || !strings.Contains(got.stderr, "job job-1 was admitted") {
		t.Fatalf("run with activation error: %+v", got)
	}
	checkPin(t, f.cwd, "candidate-1", commit)

	f.worker.activateErr = nil
	got = invoke(t.Context(), f.cli, cwd, args...)
	if got.code != 0 || got.stdout != "job-1\n" {
		t.Fatalf("replayed run: %+v", got)
	}
	checkPin(t, f.cwd, "candidate-1", commit)
	checkPin(t, f.cwd, "candidate-2", "")

	args[len(args)-1] = "different input"
	got = invoke(t.Context(), f.cli, cwd, args...)
	if got.code != 1 || got.stdout != "" || !strings.Contains(got.stderr, "different --request-id") {
		t.Fatalf("conflicting retry: %+v", got)
	}
	checkPin(t, f.cwd, "candidate-3", "")

	snapshot, err := f.state.Snapshot(t.Context())
	if err != nil || len(snapshot.Jobs) != 1 || f.worker.activations.Load() != 2 {
		t.Fatalf("snapshot: %+v, %v, activations: %d", snapshot, err, f.worker.activations.Load())
	}
	req := snapshot.Jobs[0].Request
	if req.Source.Worktree != git(t, linked, "rev-parse", "--show-toplevel") || req.Source.WorkingDir != "app" ||
		req.Source.Commit != commit || req.Source.Branch != "feature/local" ||
		!reflect.DeepEqual(req.Argv, argv) || req.WaitTimeout != 2*time.Minute || req.RunTimeout != 5*time.Second {
		t.Fatalf("stored request %+v", req)
	}
}

func TestConcurrentRetriesKeepAdmittedPin(t *testing.T) {
	f := newFixture(t)
	f.mustRun(t, "init", "--use-main-worktree")
	var wg sync.WaitGroup
	results := make(chan result, 4)
	for range cap(results) {
		wg.Go(func() {
			results <- invoke(t.Context(), f.cli, f.cwd, "run", "--request-id", "shared", "--", "build")
		})
	}
	wg.Wait()
	close(results)
	snap, err := f.state.Snapshot(t.Context())
	if err != nil || len(snap.Jobs) != 1 {
		t.Fatalf("snapshot: %+v, %v", snap, err)
	}
	job := snap.Jobs[0]
	for got := range results {
		if got.code != 0 || got.stdout != "job-1\n" {
			t.Fatalf("concurrent submission: %+v", got)
		}
	}
	checkPin(t, f.cwd, job.ID, job.Request.Source.Commit)
	if refs := git(t, f.cwd, "for-each-ref", "--format=%(refname)", "refs/xcodequeue/jobs"); refs != "refs/xcodequeue/jobs/"+job.ID {
		t.Fatalf("refs after retries: %q", refs)
	}
}
