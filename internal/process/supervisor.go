package process

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// ErrToolActivityUnverified is wrapped by Inspect when a tool that keeps a
// daemon outside the process group was involved and no ToolCheck cleared it.
var ErrToolActivityUnverified = errors.New("tool daemon activity could not be verified as stopped")

var (
	errNoProcess = errors.New("no such process")
	// Other platforms compile but refuse to launch or verify anything, so
	// callers fail closed instead of treating missing evidence as quiescence.
	errUnsupported = errors.New("process supervision is only implemented on macOS")
)

// DefaultDaemonTools are executables known or expected to hand work to a
// server that outlives the client's process group. Matching is on the
// executable name, also with a "-" suffix such as "bazel-real".
var DefaultDaemonTools = []string{"bazel", "bazelisk", "steve"}

// ToolCheck verifies that a tool's out-of-group daemon is not doing work for a
// job. Check must return ActivityStopped only on positive evidence.
type ToolCheck interface {
	Applies(spec ports.ProcessSpec) bool
	Check(ctx context.Context, spec ports.ProcessSpec) (model.ProcessActivity, error)
}

// Options configures a Supervisor. Zero values select the defaults.
type Options struct {
	Environ       []string // Source environment; nil uses os.Environ().
	ExtraEnvNames []string // Additional variable names to pass through.

	GracePeriod  time.Duration // After SIGINT before SIGTERM. Default 10s.
	TermPeriod   time.Duration // After SIGTERM before SIGKILL. Default 10s.
	KillPeriod   time.Duration // After SIGKILL before reporting unverified. Default 5s.
	DrainPeriod  time.Duration // Output drain after the group ends. Default 2s.
	PollPeriod   time.Duration // Group polling while stopping. Default 50ms.
	SamplePeriod time.Duration // Daemon tool sampling while running. Default 1s.

	LogLimit  int64 // Bytes kept on disk per job. Default DefaultLogLimit.
	TailLimit int   // Bytes returned by Tail. Default DefaultTailLimit.

	DaemonTools []string // nil uses DefaultDaemonTools.
	ToolChecks  []ToolCheck

	Now func() time.Time
}

// Supervisor implements ports.Process and ports.Logs for macOS.
type Supervisor struct {
	opts Options
	Logs
}

var (
	_ ports.Process = (*Supervisor)(nil)
	_ ports.Logs    = (*Supervisor)(nil)
)

func New(opts Options) *Supervisor {
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&opts.GracePeriod, 10*time.Second)
	def(&opts.TermPeriod, 10*time.Second)
	def(&opts.KillPeriod, 5*time.Second)
	def(&opts.DrainPeriod, 2*time.Second)
	def(&opts.PollPeriod, 50*time.Millisecond)
	def(&opts.SamplePeriod, time.Second)
	if opts.LogLimit <= 0 {
		opts.LogLimit = DefaultLogLimit
	}
	if opts.DaemonTools == nil {
		opts.DaemonTools = DefaultDaemonTools
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	return &Supervisor{opts: opts, Logs: Logs{MaxBytes: opts.TailLimit}}
}

func (s *Supervisor) LookupIdentity(ctx context.Context, pid int) (model.ProcessIdentity, error) {
	if err := ctx.Err(); err != nil {
		return model.ProcessIdentity{}, err
	}
	p, err := readProc(pid)
	// A zombie has terminated and cannot own anything.
	if errors.Is(err, errNoProcess) || (err == nil && p.Zombie) {
		return model.ProcessIdentity{}, fmt.Errorf("process %d: %w", pid, ports.ErrProcessMissing)
	}
	if err != nil {
		return model.ProcessIdentity{}, err
	}
	return model.ProcessIdentity{PID: p.PID, GroupID: p.PGID, StartID: p.Start.String()}, nil
}

// Start launches argv directly in its own session and process group with the
// documented environment, stdin from /dev/null and both output streams
// interleaved into the job log. The log is created before launch, so a missing
// log proves that no child was launched for the job.
func (s *Supervisor) Start(ctx context.Context, spec ports.ProcessSpec) (ports.LaunchResult, error) {
	notLaunched := ports.LaunchResult{Activity: model.ActivityStopped}
	if err := ctx.Err(); err != nil {
		return notLaunched, err
	}
	if !platformSupported {
		return notLaunched, errUnsupported
	}
	if err := validateSpec(spec); err != nil {
		return notLaunched, err
	}
	log, err := createLog(spec.Log, s.opts.LogLimit)
	if err != nil {
		return notLaunched, err
	}
	failLaunch := func(err error) (ports.LaunchResult, error) {
		log.note("launch failed: %v", err)
		log.close()
		return notLaunched, fmt.Errorf("launch %q: %w", spec.Argv[0], err)
	}

	r, w, err := os.Pipe()
	if err != nil {
		return failLaunch(err)
	}
	cmd := exec.Command(spec.Argv[0], spec.Argv[1:]...)
	if cmd.Err != nil {
		r.Close()
		w.Close()
		return failLaunch(cmd.Err)
	}
	cmd.Dir = spec.Directory
	cmd.Env = buildEnv(s.opts.Environ, s.opts.ExtraEnvNames, spec.Log.JobID)
	cmd.Stdout, cmd.Stderr = w, w
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// exec.Cmd.Start reaps a child whose exec failed, so an error here
	// verifies that nothing is running.
	err = cmd.Start()
	w.Close()
	if err != nil {
		r.Close()
		return failLaunch(err)
	}
	started := s.opts.Now()
	h := newHandle(s, spec, cmd, r, log, started)
	p, err := readProc(cmd.Process.Pid)
	if err != nil {
		h.identity = model.ProcessIdentity{PID: cmd.Process.Pid, GroupID: cmd.Process.Pid}
		h.abort(fmt.Sprintf("could not read launched process identity: %v", err))
		go h.supervise()
		return ports.LaunchResult{Handle: h}, fmt.Errorf("read launched process identity: %w", err)
	}
	h.identity = model.ProcessIdentity{PID: p.PID, GroupID: p.PGID, StartID: p.Start.String()}
	h.start = p.Start
	go h.supervise()
	return ports.LaunchResult{Handle: h}, nil
}

func validateSpec(spec ports.ProcessSpec) error {
	if len(spec.Argv) == 0 || spec.Argv[0] == "" {
		return errors.New("process argv must name an executable")
	}
	if !filepath.IsAbs(spec.Directory) {
		return fmt.Errorf("process directory %q is not absolute", spec.Directory)
	}
	info, err := os.Stat(spec.Directory)
	if err != nil {
		return fmt.Errorf("process directory: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("process directory %q is not a directory", spec.Directory)
	}
	if spec.RunTimeout < 0 {
		return errors.New("run timeout must not be negative")
	}
	_, err = LogPath(spec.Log)
	return err
}

// Inspect looks for the identified session and process group, for any process
// that inherited the job's environment marker, and, for daemon tools, for a
// ToolCheck verdict. With a nil identity the marker scan is bounded by the
// log's creation, and a missing log verifies that nothing was launched.
func (s *Supervisor) Inspect(ctx context.Context, identity *model.ProcessIdentity, spec ports.ProcessSpec) (model.ProcessActivity, error) {
	if err := ctx.Err(); err != nil {
		return model.ActivityUnverified, err
	}
	if !platformSupported {
		return model.ActivityUnverified, errUnsupported
	}
	path, err := LogPath(spec.Log)
	if err != nil {
		return model.ActivityUnverified, err
	}
	var since startTime
	if identity != nil {
		start, err := parseStartID(identity.StartID)
		if err != nil {
			return model.ActivityUnverified, err
		}
		since = start
		members, err := liveMembers(identity)
		if err != nil {
			return model.ActivityUnverified, err
		}
		if len(members) > 0 {
			return model.ActivityLive, nil
		}
	} else {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return model.ActivityStopped, nil
		}
		if err != nil {
			return model.ActivityUnverified, fmt.Errorf("inspect launch log: %w", err)
		}
		// Allow for coarse file timestamps relative to process start times.
		since = startTimeOf(fileBirth(info).Add(-time.Second))
	}
	escaped, unreadable, err := markedProcesses(spec.Log.JobID, since)
	if err != nil {
		return model.ActivityUnverified, err
	}
	daemon := s.isDaemonTool(spec.Argv[0])
	if len(escaped) == 0 && len(unreadable) == 0 && !daemon {
		return model.ActivityStopped, nil
	}
	if activity, checked, err := s.runToolChecks(ctx, spec); checked {
		return activity, err
	}
	switch {
	case len(escaped) > 0:
		return model.ActivityLive, nil
	case len(unreadable) > 0:
		return model.ActivityUnverified, fmt.Errorf("processes started after launch could not be inspected: %s", strings.Join(unreadable, ", "))
	default:
		return model.ActivityUnverified, fmt.Errorf("%s: %w", filepath.Base(spec.Argv[0]), ErrToolActivityUnverified)
	}
}

// runToolChecks reports checked=false when no check applies. Every applicable
// check must report stopped for the combined verdict to be stopped.
func (s *Supervisor) runToolChecks(ctx context.Context, spec ports.ProcessSpec) (model.ProcessActivity, bool, error) {
	checked := false
	for _, check := range s.opts.ToolChecks {
		if !check.Applies(spec) {
			continue
		}
		checked = true
		activity, err := check.Check(ctx, spec)
		if err != nil || activity != model.ActivityStopped {
			if activity == model.ActivityStopped || activity == "" {
				activity = model.ActivityUnverified
			}
			return activity, true, err
		}
	}
	return model.ActivityStopped, checked, nil
}

func (s *Supervisor) isDaemonTool(name string) bool {
	base := filepath.Base(name)
	return slices.ContainsFunc(s.opts.DaemonTools, func(tool string) bool {
		return base == tool || strings.HasPrefix(base, tool+"-")
	})
}

// liveMembers lists non-zombie processes in the identified session or group.
// XNU never allocates a PID that is still in use as a group or session ID, so
// a different process holding the leader PID proves that both have ended.
func liveMembers(identity *model.ProcessIdentity) ([]procInfo, error) {
	leader, err := readProc(identity.PID)
	switch {
	case errors.Is(err, errNoProcess):
	case err != nil:
		return nil, err
	case leader.Start.String() != identity.StartID:
		return nil, nil
	}
	group, err := listGroup(identity.GroupID)
	if err != nil {
		return nil, err
	}
	session, err := listSession(identity.PID)
	if err != nil {
		return nil, err
	}
	seen := map[int]bool{}
	var live []procInfo
	for _, p := range append(group, session...) {
		if p.Zombie || seen[p.PID] {
			continue
		}
		seen[p.PID] = true
		live = append(live, p)
	}
	return live, nil
}

// markedProcesses finds the caller's live processes started no earlier than
// since whose exec environment carries the job marker. Live processes whose
// exec environment cannot be read are returned as unreadable.
func markedProcesses(jobID string, since startTime) ([]procInfo, []string, error) {
	procs, err := listUser(os.Geteuid())
	if err != nil {
		return nil, nil, err
	}
	size, err := argMax()
	if err != nil {
		return nil, nil, err
	}
	buf := make([]byte, size)
	marker := JobEnvVar + "=" + jobID
	self := os.Getpid()
	var found []procInfo
	var unreadable []string
	for _, p := range procs {
		if p.Zombie || p.PID == self || p.Start.before(since) {
			continue
		}
		env, err := readMarkedEnv(p, buf)
		if errors.Is(err, errNoProcess) {
			continue
		}
		if err != nil {
			unreadable = append(unreadable, fmt.Sprintf("%d (%s): %v", p.PID, p.Comm, err))
			continue
		}
		if slices.Contains(env, marker) {
			found = append(found, p)
		}
	}
	return found, unreadable, nil
}

// readMarkedEnv reads a process's exec environment. The kernel refuses while a
// process is exiting or between exec stages, so it retries briefly and
// returns errNoProcess for one that exited or is exiting, which can no longer
// do build work.
func readMarkedEnv(p procInfo, buf []byte) ([]string, error) {
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 5 * time.Millisecond)
		}
		var env []string
		if env, err = processEnv(p.PID, buf); err == nil {
			return env, nil
		}
		now, rerr := readProc(p.PID)
		if errors.Is(rerr, errNoProcess) ||
			(rerr == nil && (now.Zombie || now.Exiting || now.Start != p.Start)) {
			return nil, errNoProcess
		}
	}
	return nil, err
}
