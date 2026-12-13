// Package e2e drives the built xq binary against temporary Git repositories.
// See README.md for the command and the scenario list.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const (
	commandTimeout = 60 * time.Second // per xq or git invocation
	stepTimeout    = 30 * time.Second // per polled condition
)

var (
	xqBinary      string // built once in TestMain
	fixtureBinary string
)

func TestMain(m *testing.M) {
	if runtime.GOOS != "darwin" {
		fmt.Println("skipping XQ-18 end-to-end tests: xq supports macOS only")
		os.Exit(0)
	}
	dir, err := os.MkdirTemp("", "xq-e2e-bin-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := func() int {
		defer os.RemoveAll(dir)
		xqBinary = filepath.Join(dir, "xq")
		fixtureBinary = filepath.Join(dir, "fixtureprog")
		xqArgs := []string{"build", "-o", xqBinary}
		if os.Getenv("XQ_E2E_RACE") == "1" {
			xqArgs = append(xqArgs, "-race")
		}
		for _, args := range [][]string{
			append(xqArgs, "xcodequeue/cmd/xq"),
			{"build", "-o", fixtureBinary, "xcodequeue/tests/e2e/fixtureprog"},
		} {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			out, err := exec.CommandContext(ctx, goTool(), args...).CombinedOutput()
			cancel()
			if err != nil {
				fmt.Fprintf(os.Stderr, "go %s: %v\n%s", strings.Join(args, " "), err, out)
				return 1
			}
		}
		return m.Run()
	}()
	os.Exit(code)
}

func goTool() string {
	if path, err := exec.LookPath("go"); err == nil {
		return path
	}
	return filepath.Join(runtime.GOROOT(), "bin", "go")
}

// fixture is one isolated HOME with a main worktree, a linked task worktree
// and an unrelated repository. Nothing outside root is read or written,
// except the fixture processes started by the queue.
type fixture struct {
	t        *testing.T
	root     string
	home     string
	bin      string // HOME/.local/bin, holding the installed xq
	xq       string
	repo     string // main worktree
	task     string // linked task worktree on branch "task"
	other    string // unrelated repository
	barrier  string // XQ_TEST_BARRIER_DIR
	evidence string // fixture program output, outside every checkout
	env      []string

	stateDir string // filled by init
	builder  string

	mu         sync.Mutex
	transcript []string
	releases   []string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{
		t:        t,
		root:     root,
		home:     filepath.Join(root, "home"),
		repo:     filepath.Join(root, "repo"),
		task:     filepath.Join(root, "task"),
		other:    filepath.Join(root, "other"),
		barrier:  filepath.Join(root, "barrier"),
		evidence: filepath.Join(root, "evidence"),
	}
	f.bin = filepath.Join(f.home, ".local", "bin")
	f.xq = filepath.Join(f.bin, "xq")
	tmp := filepath.Join(root, "tmp")
	for _, dir := range []string{f.bin, f.repo, f.other, f.barrier, f.evidence, tmp} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// Install the binary the way the README does, away from the source tree.
	data, err := os.ReadFile(xqBinary)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.xq, data, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(f.home, ".gitconfig"), "[user]\n\tname = XQ E2E\n\temail = xq-e2e@example.invalid\n"+
		"[init]\n\tdefaultBranch = main\n[commit]\n\tgpgsign = false\n[gc]\n\tauto = 0\n")

	path := []string{f.bin, "/usr/bin", "/bin", "/usr/sbin", "/sbin"}
	for _, tool := range []string{"python3", "node", "jq"} {
		if p, err := exec.LookPath(tool); err == nil && !slices.Contains(path, filepath.Dir(p)) {
			path = append(path, filepath.Dir(p))
		}
	}
	f.env = []string{
		"HOME=" + f.home,
		"PATH=" + strings.Join(path, ":"),
		"TMPDIR=" + tmp,
		"USER=" + os.Getenv("USER"),
		"LOGNAME=" + os.Getenv("LOGNAME"),
		"LANG=en_US.UTF-8",
		"GIT_CONFIG_NOSYSTEM=1",
		"GORACE=atexit_sleep_ms=0",
		"XQ_TEST_BARRIER_DIR=" + f.barrier,
		"XQ_TEST_POLL_INTERVAL=20ms",
		"XQ_TEST_CANCEL_POLL_INTERVAL=20ms",
		"XQ_TEST_RECHECK_INTERVAL=100ms",
		"XQ_TEST_IDLE_TIMEOUT=500ms",
	}

	writeFile(t, filepath.Join(f.repo, "README.md"), "fixture repository\n")
	writeFile(t, filepath.Join(f.repo, "app", "VERSION"), "v0\n")
	writeFile(t, filepath.Join(f.repo, "app", "Sources", "main.txt"), "source\n")
	f.git(f.repo, "init", "-q")
	f.git(f.repo, "add", "-A")
	f.git(f.repo, "commit", "-q", "-m", "base")
	f.git(f.repo, "worktree", "add", "-q", "-b", "task", f.task)
	writeFile(t, filepath.Join(f.other, "README.md"), "unrelated\n")
	f.git(f.other, "init", "-q")
	f.git(f.other, "add", "-A")
	f.git(f.other, "commit", "-q", "-m", "other")

	// Cleanups run last-in first-out, so this one captures evidence and
	// stops leftovers before t.TempDir removes the fixture.
	t.Cleanup(f.teardown)
	return f
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func (f *fixture) logf(format string, args ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.transcript = append(f.transcript, time.Now().Format("15:04:05.000")+" "+fmt.Sprintf(format, args...))
}

// result is one completed xq invocation.
type result struct {
	args   []string
	dir    string
	code   int
	stdout string
	stderr string
}

func (r result) String() string {
	return fmt.Sprintf("xq %q in %s: exit %d\nstdout:\n%s\nstderr:\n%s", r.args, r.dir, r.code, r.stdout, r.stderr)
}

func (f *fixture) command(ctx context.Context, dir string, extraEnv []string, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = append(slices.Clone(f.env), extraEnv...)
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

// run invokes the installed xq binary with a bounded timeout.
func (f *fixture) run(dir string, args ...string) result {
	return f.runEnv(dir, nil, args...)
}

func (f *fixture) runEnv(dir string, extraEnv []string, args ...string) result {
	return f.runBinary(dir, extraEnv, f.xq, args...)
}

func (f *fixture) runBinary(dir string, extraEnv []string, binary string, args ...string) result {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	cmd := f.command(ctx, dir, extraEnv, binary, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	r := result{args: args, dir: dir, stdout: stdout.String(), stderr: stderr.String()}
	var exitErr *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exitErr) && ctx.Err() == nil:
		r.code = exitErr.ExitCode()
	default:
		f.logf("%s\nerror: %v", r, err)
		f.t.Fatalf("xq %q did not complete: %v\nstdout:\n%s\nstderr:\n%s", args, err, r.stdout, r.stderr)
	}
	f.logf("%s", r)
	return r
}

// ok runs xq and requires a zero exit status.
func (f *fixture) ok(dir string, args ...string) result {
	f.t.Helper()
	r := f.run(dir, args...)
	if r.code != 0 {
		f.t.Fatalf("expected success:\n%s", r)
	}
	return r
}

// refuse runs xq and requires a nonzero status with a stderr diagnostic.
func (f *fixture) refuse(dir string, args ...string) result {
	f.t.Helper()
	r := f.run(dir, args...)
	if r.code == 0 || strings.TrimSpace(r.stderr) == "" {
		f.t.Fatalf("expected a refusal with a diagnostic:\n%s", r)
	}
	return r
}

func (f *fixture) git(dir string, args ...string) string {
	f.t.Helper()
	out, err := f.gitErr(dir, args...)
	if err != nil {
		f.t.Fatalf("git %q in %s: %v\n%s", args, dir, err, out)
	}
	return out
}

func (f *fixture) gitErr(dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	out, err := f.command(ctx, dir, nil, "git", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (f *fixture) commit(dir, path, content, message string) string {
	f.t.Helper()
	writeFile(f.t, filepath.Join(dir, path), content)
	f.git(dir, "add", "--", path)
	f.git(dir, "commit", "-q", "-m", message)
	return f.git(dir, "rev-parse", "HEAD")
}

// initQueue registers the repository and records its state and builder paths.
func (f *fixture) initQueue(dir string, args ...string) result {
	f.t.Helper()
	r := f.ok(dir, append([]string{"init"}, args...)...)
	for _, line := range strings.Split(r.stdout, "\n") {
		if _, path, ok := strings.Cut(line, " builder at "); ok {
			f.builder = path
		}
		if path, ok := strings.CutPrefix(line, "Queue state at "); ok {
			f.stateDir = path
		}
	}
	if f.builder == "" || f.stateDir == "" {
		f.t.Fatalf("init output lacks builder or state paths:\n%s", r)
	}
	return r
}

// fixtureArgv returns the job argv for the fixture program.
func fixtureArgv(steps ...string) []string {
	return append([]string{fixtureBinary}, steps...)
}

// submit runs xq run and returns the admitted job reference.
func (f *fixture) submit(dir string, options []string, argv []string) (string, result) {
	f.t.Helper()
	args := append(append([]string{"run"}, options...), "--")
	r := f.ok(dir, append(args, argv...)...)
	digits, _ := strings.CutPrefix(r.stdout, "job-")
	sequence, err := strconv.ParseUint(strings.TrimSuffix(digits, "\n"), 10, 64)
	if err != nil || sequence == 0 || r.stdout != fmt.Sprintf("job-%d\n", sequence) {
		f.t.Fatalf("xq run did not print one numbered job reference:\n%s", r)
	}
	return strings.TrimSuffix(r.stdout, "\n"), r
}

// path returns an evidence path that the fixture program can write.
func (f *fixture) path(name string) string {
	return filepath.Join(f.evidence, name)
}

// releasePath returns a file a fixture job can await. Teardown creates every
// release file so that no waiting fixture program outlives the test.
func (f *fixture) releasePath(name string) string {
	p := f.path("release-" + name)
	f.mu.Lock()
	f.releases = append(f.releases, p)
	f.mu.Unlock()
	return p
}

func (f *fixture) release(path string) {
	f.t.Helper()
	f.logf("release %s", path)
	writeFile(f.t, path, "go\n")
}

// --- Status -------------------------------------------------------------

type diagnostic struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Hint    string `json:"hint"`
}

type builderStatus struct {
	Mode        string      `json:"mode"`
	Path        string      `json:"path"`
	Health      string      `json:"health"`
	BlockReason *diagnostic `json:"block_reason"`
}

type jobStatus struct {
	ID           string      `json:"id"`
	RecheckToken string      `json:"recheck_token"`
	Sequence     uint64      `json:"sequence"`
	Phase        string      `json:"phase"`
	Outcome      string      `json:"outcome"`
	Commit       string      `json:"commit"`
	Branch       string      `json:"branch"`
	SourcePath   string      `json:"source_path"`
	Argv         []string    `json:"argv"`
	AdmittedAt   time.Time   `json:"admitted_at"`
	ClaimedAt    *time.Time  `json:"claimed_at"`
	StartedAt    *time.Time  `json:"started_at"`
	ExitedAt     *time.Time  `json:"exited_at"`
	FinishedAt   *time.Time  `json:"finished_at"`
	LastOutputAt *time.Time  `json:"last_output_at"`
	QueueSeconds float64     `json:"queue_seconds"`
	RunSeconds   *float64    `json:"run_seconds"`
	ExitCode     *int        `json:"exit_code"`
	Diagnostic   *diagnostic `json:"diagnostic"`
}

type queueStatus struct {
	QueueToken    string        `json:"queue_token"`
	SchemaVersion int           `json:"schema_version"`
	Paused        bool          `json:"paused"`
	Builder       builderStatus `json:"builder"`
	ReadyToEdit   bool          `json:"ready_to_edit"`
	ActiveJobID   string        `json:"active_job_id"`
	Jobs          []jobStatus   `json:"jobs"`
}

func (q queueStatus) job(id string) *jobStatus {
	for i := range q.Jobs {
		if q.Jobs[i].ID == id {
			return &q.Jobs[i]
		}
	}
	return nil
}

func (j jobStatus) state() string {
	if j.Outcome != "" {
		return j.Outcome
	}
	return j.Phase
}

func (f *fixture) status() queueStatus {
	f.t.Helper()
	r := f.ok(f.task, "status", "--json")
	var q queueStatus
	if err := json.Unmarshal([]byte(r.stdout), &q); err != nil {
		f.t.Fatalf("decode status: %v\n%s", err, r)
	}
	if q.SchemaVersion != 1 {
		f.t.Fatalf("status schema_version %d", q.SchemaVersion)
	}
	return q
}

func (f *fixture) job(id string) jobStatus {
	f.t.Helper()
	r := f.ok(f.task, "status", id, "--json")
	var single struct {
		SchemaVersion int       `json:"schema_version"`
		Job           jobStatus `json:"job"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &single); err != nil || single.SchemaVersion != 1 || single.Job.ID != id {
		f.t.Fatalf("decode job status: %v\n%s", err, r)
	}
	return single.Job
}

// eventually polls cond until it succeeds or stepTimeout passes. cond
// returns a description of the last observed state for the failure message.
func (f *fixture) eventually(what string, cond func() (bool, string)) {
	f.t.Helper()
	deadline := time.Now().Add(stepTimeout)
	for {
		ok, last := cond()
		if ok {
			return
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("timed out after %s waiting for %s; last observed: %s", stepTimeout, what, last)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// waitState polls job status until it is in one of the given phases or outcomes.
func (f *fixture) waitState(id string, states ...string) jobStatus {
	f.t.Helper()
	var job jobStatus
	f.eventually(fmt.Sprintf("job %s to reach %v", id, states), func() (bool, string) {
		job = f.job(id)
		return slices.Contains(states, job.state()), job.state()
	})
	return job
}

// waitDone uses xq wait and returns the final job status and the wait result.
func (f *fixture) waitDone(id string) (jobStatus, result) {
	f.t.Helper()
	r := f.run(f.task, "wait", id, "--timeout", stepTimeout.String())
	if r.code == 124 {
		f.t.Fatalf("job %s did not finish:\n%s", id, r)
	}
	job := f.job(id)
	if job.Outcome == "" {
		f.t.Fatalf("xq wait returned before job %s finished:\n%s", id, r)
	}
	if (r.code == 0) != (job.Outcome == "succeeded") || !strings.Contains(r.stdout, job.Outcome) {
		f.t.Fatalf("xq wait exit status and output disagree with outcome %s:\n%s", job.Outcome, r)
	}
	return job, r
}

func (f *fixture) awaitFile(path string) {
	f.t.Helper()
	f.eventually("file "+path, func() (bool, string) { return exists(path), "missing" })
}

// reached waits for a barrier marker and returns the job ID that reached it.
func (f *fixture) reached(checkpoint string) string {
	f.t.Helper()
	prefix := "reached-" + checkpoint + "-"
	var id string
	f.eventually("barrier "+checkpoint, func() (bool, string) {
		entries, _ := os.ReadDir(f.barrier)
		for _, e := range entries {
			if after, ok := strings.CutPrefix(e.Name(), prefix); ok {
				id = after
				return true, ""
			}
		}
		return false, fmt.Sprint(entries)
	})
	return id
}

func (f *fixture) hold(checkpoint string) {
	f.t.Helper()
	writeFile(f.t, filepath.Join(f.barrier, "hold-"+checkpoint), "")
	f.logf("hold %s", checkpoint)
}

func (f *fixture) unhold(checkpoint string) {
	f.t.Helper()
	if err := os.Remove(filepath.Join(f.barrier, "hold-"+checkpoint)); err != nil {
		f.t.Fatal(err)
	}
	f.logf("unhold %s", checkpoint)
}

// --- Fixture program evidence ------------------------------------------

type fixtureRecord struct {
	Argv  []string          `json:"argv"`
	Cwd   string            `json:"cwd"`
	PID   int               `json:"pid"`
	PGID  int               `json:"pgid"`
	JobID string            `json:"job_id"`
	Reads map[string]string `json:"reads"`
}

func (f *fixture) record(path string) fixtureRecord {
	f.t.Helper()
	var rec fixtureRecord
	if err := json.Unmarshal([]byte(readFile(f.t, path)), &rec); err != nil {
		f.t.Fatalf("decode %s: %v", path, err)
	}
	return rec
}

// alive reports whether pid exists and is not a zombie.
func alive(pid int) bool {
	if pid <= 0 || syscall.Kill(pid, 0) != nil {
		return false
	}
	out, err := exec.Command("/bin/ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	return err == nil && !strings.HasPrefix(strings.TrimSpace(string(out)), "Z")
}

// --- Git and queue state -----------------------------------------------

// checkout is the observable state of one worktree.
type checkout struct {
	Head   string // commit
	Branch string // symbolic ref, empty when detached
	Status string // porcelain v1 with untracked files
}

func (f *fixture) checkoutState(dir string) checkout {
	f.t.Helper()
	branch, err := f.gitErr(dir, "symbolic-ref", "-q", "HEAD")
	if err != nil {
		branch = ""
	}
	return checkout{
		Head:   f.git(dir, "rev-parse", "HEAD"),
		Branch: branch,
		Status: f.git(dir, "status", "--porcelain=v1", "--untracked-files=all"),
	}
}

// storedJobID reads the canonical ID for checks against internal artifacts.
func (f *fixture) storedJobID(reference string) string {
	f.t.Helper()
	var state struct {
		Jobs []struct {
			ID       string `json:"id"`
			Sequence uint64 `json:"sequence"`
		} `json:"jobs"`
	}
	data := readFile(f.t, filepath.Join(f.stateDir, "state.json"))
	if err := json.Unmarshal([]byte(data), &state); err != nil {
		f.t.Fatalf("decode stored jobs: %v", err)
	}
	for _, job := range state.Jobs {
		if fmt.Sprintf("job-%d", job.Sequence) == reference {
			return job.ID
		}
	}
	f.t.Fatalf("no stored ID for %s", reference)
	return ""
}

func (f *fixture) pin(id string) string {
	out, _ := f.gitErr(f.repo, "for-each-ref", "--format=%(objectname)", "refs/xcodequeue/jobs/"+id)
	return out
}

func (f *fixture) jobRef(reference string) string {
	f.t.Helper()
	return f.pin(f.storedJobID(reference))
}

// waitRefReleased polls because a job becomes terminal before its ref is deleted.
func (f *fixture) waitRefReleased(reference string) {
	f.t.Helper()
	id := f.storedJobID(reference)
	f.eventually("release of refs/xcodequeue/jobs/"+id, func() (bool, string) {
		ref := f.pin(id)
		return ref == "", ref
	})
}

func (f *fixture) queueRefs() string {
	out, _ := f.gitErr(f.repo, "for-each-ref", "--format=%(refname) %(objectname)", "refs/xcodequeue/")
	return out
}

// lockHeld probes the worker lock. Use it only when no worker activation can
// race with the probe, since a probe could make a starting worker yield.
func lockHeld(stateDir string) (bool, error) {
	file, err := os.OpenFile(filepath.Join(stateDir, "worker.lock"), os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer file.Close()
	err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
}

func (f *fixture) workerPID() int {
	data, err := os.ReadFile(filepath.Join(f.stateDir, "worker.pid"))
	if err != nil {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
	return pid
}

// waitWorkerExit waits for the idle worker to release its lock.
func (f *fixture) waitWorkerExit() {
	f.t.Helper()
	f.eventually("worker exit", func() (bool, string) {
		held, err := lockHeld(f.stateDir)
		return err == nil && !held, fmt.Sprintf("held=%v err=%v", held, err)
	})
}

// stateJournal reads the persisted active lease for the worker death scenario.
func (f *fixture) stateJournal() (jobID string, pid int) {
	f.t.Helper()
	var doc struct {
		Active *struct {
			JobID   string `json:"job_id"`
			Journal struct {
				Process *struct {
					PID int `json:"pid"`
				} `json:"process"`
			} `json:"journal"`
		} `json:"active"`
	}
	data, err := os.ReadFile(filepath.Join(f.stateDir, "state.json"))
	if err != nil {
		f.t.Fatal(err)
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		f.t.Fatalf("decode state.json: %v", err)
	}
	if doc.Active == nil {
		return "", 0
	}
	if doc.Active.Journal.Process == nil {
		return doc.Active.JobID, 0
	}
	return doc.Active.JobID, doc.Active.Journal.Process.PID
}

// --- Teardown and failure evidence -------------------------------------

func (f *fixture) teardown() {
	f.mu.Lock()
	releases := slices.Clone(f.releases)
	f.mu.Unlock()
	if f.t.Failed() {
		f.dumpEvidence()
	}
	for _, p := range releases {
		_ = os.WriteFile(p, []byte("teardown\n"), 0o600)
	}
	if entries, err := os.ReadDir(f.barrier); err == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "hold-") {
				_ = os.Remove(filepath.Join(f.barrier, e.Name()))
			}
		}
	}

	// The worker must exit on its own once idle; kill it only as a last resort.
	if f.stateDir != "" {
		deadline := time.Now().Add(stepTimeout)
		for {
			held, err := lockHeld(f.stateDir)
			if err != nil || !held {
				break
			}
			if time.Now().After(deadline) {
				pid := f.workerPID()
				f.t.Errorf("worker %d still holds the queue lock at teardown; killing it", pid)
				if pid > 0 {
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	// Fixture programs carry evidence paths under root in their argv.
	for _, pid := range f.leftoverProcesses() {
		f.t.Errorf("fixture process %d outlived the test; killing it", pid)
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}

func (f *fixture) leftoverProcesses() []int {
	out, err := exec.Command("/bin/ps", "-axww", "-o", "pid=,command=").Output()
	if err != nil {
		return nil
	}
	var pids []int
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || !strings.Contains(line, f.root) {
			continue
		}
		if !strings.Contains(line, fixtureBinary) && !strings.Contains(line, f.xq) {
			continue
		}
		if pid, err := strconv.Atoi(fields[0]); err == nil && pid != os.Getpid() {
			pids = append(pids, pid)
		}
	}
	return pids
}

// dumpEvidence logs the CLI view, durable state, worker and job logs, Git
// state and related processes before the fixture is removed. With
// XQ_E2E_ARTIFACTS set, it also writes the dump to that directory.
func (f *fixture) dumpEvidence() {
	var b strings.Builder
	section := func(title, body string) {
		fmt.Fprintf(&b, "\n===== %s =====\n%s\n", title, strings.TrimRight(body, "\n"))
	}
	f.mu.Lock()
	section("transcript (xq invocations)", strings.Join(f.transcript, "\n"))
	f.mu.Unlock()

	quiet := func(dir string, args ...string) string {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		out, err := f.command(ctx, dir, nil, f.xq, args...).CombinedOutput()
		return fmt.Sprintf("%s(err=%v)", out, err)
	}
	if exists(f.task) {
		section("xq status --json", quiet(f.task, "status", "--json"))
		section("xq doctor", quiet(f.task, "doctor"))
	}
	if f.stateDir != "" {
		for _, name := range []string{"state.json", "worker.log", "worker.pid", "runner-pins.json"} {
			data, err := os.ReadFile(filepath.Join(f.stateDir, name))
			section(name, fmt.Sprintf("%s(err=%v)", tail(data, 16<<10), err))
		}
		logs, _ := filepath.Glob(filepath.Join(f.stateDir, "logs", "*"))
		for _, p := range logs {
			data, err := os.ReadFile(p)
			section("job file "+filepath.Base(p), fmt.Sprintf("%s(err=%v)", tail(data, 8<<10), err))
		}
	}
	for _, dir := range []string{f.repo, f.task, f.builder} {
		if dir == "" || !exists(dir) {
			continue
		}
		state, _ := f.gitErr(dir, "status", "--porcelain=v1", "--branch", "--untracked-files=all")
		head, _ := f.gitErr(dir, "log", "--oneline", "--decorate", "-3")
		section("git "+dir, state+"\n"+head)
	}
	if exists(f.repo) {
		section("queue refs", f.queueRefs())
		worktrees, _ := f.gitErr(f.repo, "worktree", "list", "--porcelain")
		section("git worktree list", worktrees)
	}
	entries, _ := os.ReadDir(f.evidence)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	section("evidence files", strings.Join(names, "\n"))
	barrier, _ := os.ReadDir(f.barrier)
	names = names[:0]
	for _, e := range barrier {
		names = append(names, e.Name())
	}
	section("barrier files", strings.Join(names, "\n"))
	ps, _ := exec.Command("/bin/ps", "-axww", "-o", "pid,ppid,pgid,stat,lstart,command").Output()
	var related []string
	for _, line := range strings.Split(string(ps), "\n") {
		if strings.Contains(line, f.root) {
			related = append(related, line)
		}
	}
	section("processes referencing the fixture", strings.Join(related, "\n"))

	f.t.Logf("failure evidence for %s:%s", f.t.Name(), b.String())
	if dir := os.Getenv("XQ_E2E_ARTIFACTS"); dir != "" {
		name := strings.NewReplacer("/", "_", " ", "_").Replace(f.t.Name()) + ".txt"
		if err := os.MkdirAll(dir, 0o700); err == nil {
			_ = os.WriteFile(filepath.Join(dir, name), []byte(b.String()), 0o600)
		}
	}
}

func tail(data []byte, limit int) []byte {
	if len(data) > limit {
		return append([]byte("...\n"), data[len(data)-limit:]...)
	}
	return data
}

// startXQ starts xq in the background, for concurrent clients.
func (f *fixture) startXQ(ctx context.Context, dir string, stdout, stderr io.Writer, args ...string) (*exec.Cmd, error) {
	cmd := f.command(ctx, dir, nil, f.xq, args...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	f.logf("start xq %q in %s", args, dir)
	return cmd, cmd.Start()
}
