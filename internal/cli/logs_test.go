package cli

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
	"xcodequeue/internal/process"
)

func TestLogFollowOptions(t *testing.T) {
	for _, tt := range []struct {
		args []string
		tail int
	}{
		{[]string{"job-1", "--follow"}, 100},
		{[]string{"-f", "job-1", "--tail=2"}, 2},
		{[]string{"--tail", "12", "--follow", "job-1"}, 12},
		{[]string{"job-1", "--tail", "5", "-f"}, 5},
	} {
		cmd, err := parse(append([]string{"logs"}, tt.args...))
		if err != nil || !cmd.follow || cmd.jobRef != "job-1" || cmd.tail != tt.tail {
			t.Errorf("%v: %+v, %v", tt.args, cmd, err)
		}
	}
	for _, args := range [][]string{
		{"logs", "--follow"}, {"logs", "job-1", "--tail", "0", "-f"},
		{"logs", "-f", "job-1", "extra"}, {"wait", "job-1", "--follow"}, {"status", "-f"},
	} {
		if _, err := parse(args); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

type followStore struct {
	ports.Store
	snapshot model.QueueSnapshot
	refresh  func()
	reads    int
}

func (s *followStore) Snapshot(context.Context) (model.QueueSnapshot, error) {
	s.reads++
	if s.reads > 1 && s.refresh != nil {
		s.refresh()
	}
	return s.snapshot, nil
}

// Mutating ports are deliberately nil. The on-disk reader must use the
// stored ID while CLI diagnostics always use the public number.
func newFollowCLI(t *testing.T) (*CLI, *followStore, string) {
	t.Helper()
	reg := model.Registration{Repository: model.Repository{StateDir: t.TempDir()}}
	job := model.Job{ID: "legacy-id", Sequence: 7, Phase: model.PhaseRunning}
	state := &followStore{snapshot: model.QueueSnapshot{Registration: reg, Jobs: []model.Job{job}}}
	cli := New(statusRepository{reg: reg}, func(string) (ports.Store, error) { return state, nil }, nil, process.Logs{})
	path, err := process.LogPath(ports.LogLocation{StateDir: reg.Repository.StateDir, JobID: job.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	return cli, state, path
}

func TestFollowTerminalJobs(t *testing.T) {
	cli, state, path := newFollowCLI(t)
	job := &state.snapshot.Jobs[0]
	job.Phase, job.Outcome = "", model.OutcomeCancelled
	got := invoke(t.Context(), cli, ".", "logs", "--follow", "job-7")
	if got != (result{}) {
		t.Fatalf("cancelled before launch: %+v", got)
	}
	got = invoke(t.Context(), cli, ".", "logs", "job-7")
	if got.code != 1 || got.stdout != "" || !strings.Contains(got.stderr, "xq status job-7") {
		t.Fatalf("plain missing log: %+v", got)
	}
	now := time.Now()
	job.StartedAt = &now
	got = invoke(t.Context(), cli, ".", "logs", "-f", "legacy-id")
	if got.code != 1 || !strings.Contains(got.stderr, "xq status job-7") {
		t.Fatalf("missing launched log: %+v", got)
	}
	writeFile(t, path, "")
	job.Outcome = model.OutcomeSucceeded
	if got := invoke(t.Context(), cli, ".", "logs", "job-7", "-f"); got != (result{}) {
		t.Fatalf("silent job: %+v", got)
	}
	writeFile(t, path, "before\nsame\nsame\nend")
	job.Outcome = model.OutcomeFailed
	got = invoke(t.Context(), cli, ".", "logs", "legacy-id", "-f", "--tail", "2")
	if got != (result{stdout: "same\nend"}) {
		t.Fatalf("failed job: %+v", got)
	}
	if state.reads != 5 {
		t.Fatalf("terminal job needed extra reads: %d", state.reads)
	}
}

func TestFollowDrainsAfterTerminalSnapshot(t *testing.T) {
	cli, state, path := newFollowCLI(t)
	writeFile(t, path, "skip\nsame\n\xf0")
	state.refresh = func() {
		// Commit the final bytes at the exact moment the CLI learns the
		// outcome. A final read before this snapshot would miss them.
		appendOutput(t, path, "\x9f\x9a\x80\nsame\nlast")
		state.snapshot.Jobs[0].Outcome = model.OutcomeTimedOut
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	got := invoke(ctx, cli, ".", "logs", "job-7", "--tail=2", "--follow")
	if got != (result{stdout: "same\n🚀\nsame\nlast"}) || state.reads != 2 {
		t.Fatalf("final drain: %+v after %d snapshots", got, state.reads)
	}
}

func appendOutput(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
}

type outputFunc func([]byte) (int, error)

func (f outputFunc) Write(p []byte) (int, error) { return f(p) }

func TestFollowReportsGapButContinuesThroughCompletion(t *testing.T) {
	cli, state, path := newFollowCLI(t)
	writeFile(t, path, "first\n")
	var stdout, stderr bytes.Buffer
	out := outputFunc(func(p []byte) (int, error) {
		if stdout.Len() == 0 {
			for _, text := range []string{"lost\n", "same\n", "same\n"} {
				if err := os.Rename(path, path+".1"); err != nil {
					t.Fatal(err)
				}
				writeFile(t, path, text)
			}
		}
		return stdout.Write(p)
	})
	state.refresh = func() {
		appendOutput(t, path, "last")
		state.snapshot.Jobs[0].Outcome = model.OutcomeSucceeded
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	code := cli.Run(ctx, ".", []string{"logs", "legacy-id", "-f"}, out, &stderr)
	if code != 1 || stdout.String() != "first\nsame\nsame\nlast" ||
		strings.Count(stderr.String(), "job-7") != 1 || !strings.Contains(stderr.String(), "may be missing") {
		t.Fatalf("gap: exit %d, stdout %q, stderr %q", code, stdout.String(), stderr.String())
	}
}

func TestFollowCancellationAndBrokenOutputAreReadOnly(t *testing.T) {
	f := newFixture(t)
	f.cli.logs = process.Logs{}
	f.mustRun(t, "init", "--use-main-worktree")
	ref := strings.TrimSpace(f.mustRun(t, "run", "--", "build"))
	claim, err := f.state.Claim(t.Context(), "lease", time.Now())
	if err != nil || claim.Job == nil {
		t.Fatalf("claim: %+v, %v", claim, err)
	}
	path, err := process.LogPath(ports.LogLocation{StateDir: f.state.Dir(), JobID: claim.Job.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, "first\n")
	before, err := os.ReadFile(f.state.StatePath())
	if err != nil {
		t.Fatal(err)
	}
	activations := f.worker.activations.Load()
	for _, broken := range []bool{false, true} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		var stderr bytes.Buffer
		out := outputFunc(func(p []byte) (int, error) {
			lock, err := os.OpenFile(f.state.LockPath(), os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
				t.Fatalf("state lock held during stdout write: %v", err)
			}
			if broken {
				return 0, io.ErrClosedPipe
			}
			cancel()
			return len(p), nil
		})
		code := f.cli.Run(ctx, f.cwd, []string{"logs", ref, "-f"}, out, &stderr)
		cancel()
		want := context.Canceled
		if broken {
			want = io.ErrClosedPipe
		}
		if code != 1 || !strings.Contains(stderr.String(), want.Error()) {
			t.Fatalf("broken=%v: exit %d, stderr %q", broken, code, stderr.String())
		}
	}
	after, err := os.ReadFile(f.state.StatePath())
	if err != nil || !bytes.Equal(before, after) || f.worker.activations.Load() != activations || f.worker.recoveries.Load() != 0 {
		t.Fatalf("log reader affected the queue: %v", err)
	}
}

type statePathStore struct {
	ports.Store
	path string
}

func (s statePathStore) StatePath() string { return s.path }

func TestLogStateCheckSkipsUnchangedHistory(t *testing.T) {
	file := statePathStore{path: filepath.Join(t.TempDir(), "state")}
	writeFile(t, file.path, "old")
	var check logStateCheck
	now := time.Now()
	if !check.due(file, now) || check.due(file, now.Add(time.Second)) {
		t.Fatal("expected one initial read and no immediate reread")
	}
	// The store replaces the file even when size and mtime coincide.
	replacement := file.path + ".new"
	writeFile(t, replacement, "new")
	stamp := check.last.ModTime()
	if err := os.Chtimes(replacement, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, file.path); err != nil {
		t.Fatal(err)
	}
	if !check.due(file, now.Add(2*time.Second)) || !check.due(file, now.Add(time.Minute)) {
		t.Fatal("missed replacement or periodic refresh")
	}
	if err := os.Remove(file.path); err != nil {
		t.Fatal(err)
	}
	if !check.due(file, now.Add(time.Minute+time.Second)) {
		t.Fatal("missing state must be checked through the store")
	}
}
