package runner

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"xcodequeue/internal/assets"
	"xcodequeue/internal/checkout"
	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
	"xcodequeue/internal/process"
	"xcodequeue/internal/repository"
	"xcodequeue/internal/store"
)

// gitQueue composes the real packages on a temporary repository.
type gitQueue struct {
	t       *testing.T
	main    string
	task    string
	reg     model.Registration
	repo    *repository.Repository
	store   *store.Store
	r       *Runner
	ctx     context.Context
	wg      sync.WaitGroup
	builder string
}

func (q *gitQueue) Spawn(_ context.Context, reg model.Registration) (<-chan error, error) {
	exited := make(chan error, 1)
	q.wg.Add(1)
	go func() {
		defer q.wg.Done()
		err := q.r.Serve(q.ctx, reg.Repository.StateDir)
		if err != nil && q.ctx.Err() == nil {
			q.t.Errorf("worker: %v", err)
		}
		exited <- err
	}()
	return exited, nil
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newGitQueue(t *testing.T, mode model.BuilderMode) *gitQueue {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("process supervision is implemented for macOS")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	q := &gitQueue{t: t, main: filepath.Join(base, "main"), task: filepath.Join(base, "task")}
	git(t, base, "init", "-q", "-b", "main", q.main)
	git(t, q.main, "config", "user.name", "XcodeQueue Test")
	git(t, q.main, "config", "user.email", "xq@example.invalid")
	os.MkdirAll(filepath.Join(q.main, "Project"), 0o700)
	os.WriteFile(filepath.Join(q.main, "Project", "source"), []byte("base\n"), 0o600)
	git(t, q.main, "add", ".")
	git(t, q.main, "commit", "-qm", "base")
	git(t, q.main, "worktree", "add", "-qb", "task", q.task)
	os.WriteFile(filepath.Join(q.task, "Project", "source"), []byte("task\n"), 0o600)
	git(t, q.task, "commit", "-qam", "task change")

	q.repo, err = repository.New(filepath.Join(base, "state"), filepath.Join(base, "builders"))
	if err != nil {
		t.Fatal(err)
	}
	loc, err := q.repo.Discover(t.Context(), q.main)
	if err != nil {
		t.Fatal(err)
	}
	if q.reg, err = q.repo.Setup(t.Context(), loc.Repository, mode); err != nil {
		t.Fatal(err)
	}
	q.builder = q.reg.Builder.Path
	if q.store, err = store.New(q.reg.Repository.StateDir); err != nil {
		t.Fatal(err)
	}
	if err := q.store.Initialize(t.Context(), q.reg); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	q.ctx = ctx
	q.r, err = New(Deps{
		Repository: q.repo,
		OpenStore:  func(dir string) (ports.Store, error) { return store.New(dir) },
		Checkout:   checkout.New(),
		Assets:     assets.Materializer{},
		Process: process.New(process.Options{
			GracePeriod: 2 * time.Second, TermPeriod: time.Second, KillPeriod: time.Second,
			PollPeriod: 10 * time.Millisecond, SamplePeriod: 50 * time.Millisecond,
		}),
		Spawner: q,
	}, Options{
		PollInterval: 10 * time.Millisecond, CancelPollInterval: 10 * time.Millisecond,
		RecheckInterval: 50 * time.Millisecond, IdleTimeout: 50 * time.Millisecond,
		Logf: t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		q.wg.Wait()
	})
	return q
}

// submit mirrors the CLI: resolve the task's HEAD, pin it, then admit.
func (q *gitQueue) submit(id string, argv ...string) model.Job {
	q.t.Helper()
	ctx := q.t.Context()
	loc, err := q.repo.Discover(ctx, filepath.Join(q.task, "Project"))
	if err != nil {
		q.t.Fatal(err)
	}
	sel, err := q.repo.ResolveSource(ctx, loc)
	if err != nil {
		q.t.Fatal(err)
	}
	if err := q.repo.Pin(ctx, q.reg.Repository, id, sel.Source.Commit); err != nil {
		q.t.Fatal(err)
	}
	adm, err := q.store.Enqueue(ctx, id, model.JobRequest{Source: sel.Source, Argv: argv}, time.Now())
	if err != nil {
		q.t.Fatal(err)
	}
	if err := q.r.Activate(ctx, q.reg); err != nil {
		q.t.Fatal(err)
	}
	return adm.Job
}

func (q *gitQueue) wait(what string, cond func(model.QueueSnapshot) bool) model.QueueSnapshot {
	q.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		snap, err := q.store.Snapshot(q.t.Context())
		if err != nil {
			q.t.Fatal(err)
		}
		if cond(snap) {
			return snap
		}
		if time.Now().After(deadline) {
			q.t.Fatalf("timed out waiting for %s: %+v", what, snap)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (q *gitQueue) terminal(id string) model.Job {
	q.t.Helper()
	snap := q.wait(id+" to finish", func(s model.QueueSnapshot) bool { return findJob(s, id).Outcome != "" })
	return *findJob(snap, id)
}

func (q *gitQueue) logTail(id string) string {
	tail, _ := process.Logs{}.Tail(context.Background(), ports.LogLocation{StateDir: q.reg.Repository.StateDir, JobID: id}, 20)
	return string(tail)
}

func (q *gitQueue) head() string {
	if ref, err := exec.Command("git", "-C", q.builder, "symbolic-ref", "-q", "HEAD").Output(); err == nil {
		return strings.TrimSpace(string(ref))
	}
	return git(q.t, q.builder, "rev-parse", "HEAD")
}

func (q *gitQueue) pinned(id string) bool {
	err := exec.Command("git", "-C", q.main, "show-ref", "--verify", "-q", "refs/xcodequeue/jobs/"+id).Run()
	return err == nil
}

// released waits for a job's ref to go away; the runner releases it just
// after the terminal transition becomes visible.
func (q *gitQueue) released(id string) bool {
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if !q.pinned(id) {
			return true
		}
	}
	return false
}

func (q *gitQueue) source() string {
	data, _ := os.ReadFile(filepath.Join(q.builder, "Project", "source"))
	return string(data)
}

func TestGitIntegration(t *testing.T) {
	for _, mode := range []model.BuilderMode{model.BuilderDedicated, model.BuilderMain} {
		t.Run(string(mode), func(t *testing.T) {
			q := newGitQueue(t, mode)
			original := q.head()

			// Success: the child sees the pinned commit in the equivalent directory.
			q.submit("ok", "/bin/sh", "-c", "cat source; echo built > out.tmp")
			if j := q.terminal("ok"); j.Outcome != model.OutcomeSucceeded {
				t.Fatalf("ok: %+v\n%s", j, q.logTail("ok"))
			}
			if !strings.Contains(q.logTail("ok"), "task") {
				t.Fatalf("child did not run on the pinned commit: %q", q.logTail("ok"))
			}
			if q.head() != original || q.source() != "base\n" || !q.released("ok") {
				t.Fatalf("builder not restored: head %s (was %s) source %q pinned %v", q.head(), original, q.source(), q.pinned("ok"))
			}

			// Abort during run stops the child, restores and keeps the next job queued.
			q.submit("long", "/bin/sh", "-c", "echo started; exec sleep 30")
			q.wait("long to start", func(model.QueueSnapshot) bool { return strings.Contains(q.logTail("long"), "started") })
			q.submit("behind", "/usr/bin/true")
			start := time.Now()
			if id, err := q.store.Pause(t.Context(), true, time.Now()); err != nil || id != "long" {
				t.Fatalf("pause: %q %v", id, err)
			}
			if j := q.terminal("long"); j.Outcome != model.OutcomeCancelled || time.Since(start) > 10*time.Second {
				t.Fatalf("long: %+v", j)
			}
			q.wg.Wait()
			snap, _ := q.store.Snapshot(t.Context())
			if findJob(snap, "behind").Phase != model.PhaseQueued || !snap.CheckoutVerified || q.head() != original || !q.released("long") {
				t.Fatalf("abort left unsafe state: %+v head %s", snap, q.head())
			}
			if err := q.store.Resume(t.Context()); err != nil {
				t.Fatal(err)
			}
			q.r.Activate(t.Context(), q.reg)
			q.terminal("behind")

			// A child that edits a tracked file makes restoration unsafe.
			q.submit("dirty", "/bin/sh", "-c", "echo edited > source")
			q.submit("after", "/usr/bin/true")
			if j := q.terminal("dirty"); j.Outcome != model.OutcomeSucceeded {
				t.Fatalf("dirty: %+v", j)
			}
			q.wg.Wait()
			snap, _ = q.store.Snapshot(t.Context())
			if snap.Block == nil || snap.Block.Diagnostic.Code != "restore_failed" || !q.pinned("dirty") ||
				findJob(snap, "after").ClaimedAt != nil || q.source() != "edited\n" {
				t.Fatalf("unsafe restore was not blocked with preserved content: %+v source %q", snap.Block, q.source())
			}
			if err := q.r.Recover(t.Context(), q.reg); !errors.Is(err, ports.ErrRecoveryUnsafe) {
				t.Fatalf("recover over user content: %v", err)
			}
			if q.source() != "edited\n" {
				t.Fatal("recovery rewrote preserved content")
			}
			git(t, q.builder, "checkout", "--", "Project/source")
			if err := q.r.Recover(t.Context(), q.reg); err != nil {
				t.Fatal(err)
			}
			if q.head() != original || !q.released("dirty") {
				t.Fatalf("recovery did not restore: %s", q.head())
			}
			if j := q.terminal("after"); j.Outcome != model.OutcomeSucceeded {
				t.Fatalf("after: %+v", j)
			}
		})
	}
}

func TestGitMainWorktreeBusyRequeue(t *testing.T) {
	q := newGitQueue(t, model.BuilderMain)
	edit := filepath.Join(q.main, "Project", "source")
	os.WriteFile(edit, []byte("user edit\n"), 0o600)
	job := q.submit("job", "/usr/bin/true")
	snap := q.wait("busy diagnostic", func(s model.QueueSnapshot) bool {
		j := findJob(s, "job")
		return j.Diagnostic != nil && j.Diagnostic.Code == "builder_busy"
	})
	if j := findJob(snap, "job"); j.Phase != model.PhaseQueued || j.Sequence != job.Sequence || !snap.CheckoutVerified {
		t.Fatalf("not requeued at its position: %+v", j)
	}
	diag := findJob(snap, "job").Diagnostic
	if strings.Count(diag.Message, q.builder) != 1 || !strings.Contains(diag.Hint, "Ready to edit") ||
		!strings.Contains(diag.Hint, "rechecks every 50ms") {
		t.Fatalf("missing safe edit or retry guidance: %+v", diag)
	}
	if data, _ := os.ReadFile(edit); string(data) != "user edit\n" || q.head() != "refs/heads/main" {
		t.Fatal("busy main worktree was changed")
	}
	git(t, q.main, "checkout", "--", "Project/source")
	if j := q.terminal("job"); j.Outcome != model.OutcomeSucceeded {
		t.Fatalf("job after edit removed: %+v", j)
	}
}
