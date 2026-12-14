package process

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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
// job. Applies reports whether the check verifies the named daemon tool (an
// entry of Options.DaemonTools) for the job. Only applicable checks can clear
// uncertainty about that tool. Check must return ActivityStopped only on
// positive evidence. A check never clears a live job-marked process.
type ToolCheck interface {
	Applies(tool string, spec ports.ProcessSpec) bool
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
	rec, err := createLaunchRecord(spec.Log)
	if err != nil {
		return failLaunch(err)
	}

	r, w, err := os.Pipe()
	if err != nil {
		rec.close()
		return failLaunch(err)
	}
	cmd := exec.Command(spec.Argv[0], spec.Argv[1:]...)
	if cmd.Err != nil {
		r.Close()
		w.Close()
		rec.close()
		return failLaunch(cmd.Err)
	}
	cmd.Dir = spec.Directory
	cmd.Env = buildEnv(s.opts.Environ, s.opts.ExtraEnvNames, spec.Log.JobID)
	if spec.BazelOutputBase != "" {
		cmd.Env = append(cmd.Env, "XQ_BAZEL_OUTPUT_BASE="+spec.BazelOutputBase)
	}
	if spec.BuilderSlot != "" {
		cmd.Env = append(cmd.Env,
			"XQ_BUILDER_SLOT="+spec.BuilderSlot,
			"XQ_BUILDER_ROOT="+spec.BuilderRoot,
			"XQ_SLOT_OUTPUT_DIR="+spec.SlotOutputDir,
		)
	}
	cmd.Stdout, cmd.Stderr = w, w
	cmd.ExtraFiles = []*os.File{rec.lock} // Descriptor 3 holds the launch lock.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// exec.Cmd.Start reaps a child whose exec failed, so an error here
	// verifies that nothing is running.
	err = cmd.Start()
	w.Close()
	if err != nil {
		r.Close()
		rec.close()
		return failLaunch(err)
	}
	if afterLaunchHook != nil {
		afterLaunchHook(cmd.Process.Pid)
	}
	started := s.opts.Now()
	h := newHandle(s, spec, cmd, r, log, started)
	fail := func(msg string, err error) (ports.LaunchResult, error) {
		h.abort(fmt.Sprintf("%s: %v", msg, err))
		go h.supervise()
		return ports.LaunchResult{Handle: h}, fmt.Errorf("%s: %w", msg, err)
	}
	p, err := readProc(cmd.Process.Pid)
	if err != nil {
		rec.close()
		h.identity = model.ProcessIdentity{PID: cmd.Process.Pid, GroupID: cmd.Process.Pid}
		return fail("could not read launched process identity", err)
	}
	h.identity = model.ProcessIdentity{PID: p.PID, GroupID: p.PGID, StartID: p.Start.String()}
	h.start = p.Start
	// Output stays in the pipe until supervision starts, so the log cannot
	// rotate before the identity is durable.
	if err := rec.commit(h.identity); err != nil {
		return fail("could not record launched process identity", err)
	}
	go h.supervise()
	return ports.LaunchResult{Handle: h}, nil
}

// afterLaunchHook lets tests kill the worker between launch and the durable
// identity record. It is nil outside tests.
var afterLaunchHook func(pid int)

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

// Inspect looks for the identified session and process group, for processes
// that carry the job's environment marker or may belong to the job (see
// scanJob), and, for daemon tools named by argv[0] or recorded in the job's
// daemon evidence, for a tool-specific verdict. With a nil identity it uses the
// identity from the launch record; a launch lock that is still held proves a
// live launch, and otherwise the scan is bounded by the record's or the log's
// creation. A missing log verifies that nothing was launched.
// Recovery calls Inspect under exclusive worker ownership because it records
// newly observed daemon tools before reporting live activity.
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
	tools, err := readEvidence(spec.Log)
	if err != nil {
		return model.ActivityUnverified, err
	}
	// Require the journal and the original launch record to agree.
	// Never infer a completed launch from a missing process.
	failedRecheck := spec.ClientExit != nil && spec.ClientExit.Recheck != nil && spec.ClientExit.Code != 0
	if failedRecheck && (identity == nil || !launchMatches(spec.Log, *identity)) {
		return model.ActivityUnverified, errors.New("could not match the failed job's original launch")
	}
	var since startTime
	if identity == nil {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			if len(tools) > 0 {
				return model.ActivityUnverified, errors.New("daemon evidence exists but the launch log is missing")
			}
			// Start creates the record only after the log.
			if launch, err := readLaunchRecord(spec.Log); err != nil || launch.present {
				return model.ActivityUnverified, errors.Join(errors.New("a launch record exists but the launch log is missing"), err)
			}
			return model.ActivityStopped, nil
		}
		if err != nil {
			return model.ActivityUnverified, fmt.Errorf("inspect launch log: %w", err)
		}
		launch, err := readLaunchRecord(spec.Log)
		if err != nil {
			return model.ActivityUnverified, err
		}
		switch {
		case launch.identity != nil:
			identity = launch.identity
		case launch.locked:
			return model.ActivityLive, nil
		case launch.present:
			// Launched or about to launch when the worker died, and the
			// child, if any, closed descriptor 3. Allow for coarse file
			// timestamps relative to process start times.
			since = startTimeOf(launch.birth.Add(-time.Second))
		default:
			// Nothing was launched after the log was created, or the log
			// predates launch records: scan conservatively.
			since = startTimeOf(fileBirth(info).Add(-time.Second))
		}
	}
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
			return s.recordLiveTools(spec.Log, tools, members)
		}
	}
	if tool, ok := s.daemonTool(spec.Argv[0]); ok {
		tools = addTool(tools, tool)
	}
	_, probe := s.completionProbe(tools)
	if exit := spec.ClientExit; exit != nil && exit.Code != 0 {
		xcodeFailure := model.IsXcodeBuildExit65(spec.Argv, exit.Code)
		if xcodeFailure && (len(tools) > 0 || exit.RequireIdleServer || exit.Recheck != nil && exit.Recheck.BazelOutputBase != "") {
			// A failed outer command cannot infer completion of the nested
			// tool. Only the exact block's recheck may request this proof.
			if !failedRecheck || probe == nil {
				return model.ActivityUnverified, fmt.Errorf("%w: a failed Xcode build needs a job-specific recheck and recorded Bazel activity", ErrToolActivityUnverified)
			}
		} else if failedRecheck && len(tools) > 0 {
			return model.ActivityUnverified, fmt.Errorf("%w: a failed job's helper recheck cannot verify daemon activity", ErrToolActivityUnverified)
		}
	}
	scan, err := scanJob(spec, since, identity)
	if err != nil {
		return model.ActivityUnverified, err
	}
	var probeErr error
	if probe != nil && spec.ClientExit != nil && len(scan.unknown) == 0 {
		probeErr = probe(ctx, clientCompletion{spec: spec, leader: identity, tools: tools, scan: scan})
		if probeErr == nil {
			return model.ActivityStopped, nil
		}
		if recheck := spec.ClientExit.Recheck; recheck != nil {
			recheck.ProbeFailure = probeErr.Error()
		}
	}
	switch {
	case len(scan.marked) > 0:
		// Independently observed activity; no tool verdict can clear it.
		return s.recordLiveTools(spec.Log, tools, scan.marked)
	case len(scan.unknown) > 0:
		if _, err := s.recordLiveTools(spec.Log, tools, scan.unknown); err != nil {
			return model.ActivityUnverified, err
		}
		return model.ActivityUnverified, fmt.Errorf("processes that may belong to the job are running: %s", scan.describeUnknown())
	case probeErr != nil:
		return model.ActivityUnverified, fmt.Errorf("%w: %w", ErrToolActivityUnverified, probeErr)
	case spec.ClientExit != nil && spec.ClientExit.RequireIdleServer && len(tools) == 0:
		// A lost evidence file must not turn a refused tool check into a
		// generic success just because no job-marked process is left.
		return model.ActivityUnverified, fmt.Errorf("%w: could not confirm a matching idle Bazel server after group cleanup", ErrToolActivityUnverified)
	case len(tools) == 0:
		return model.ActivityStopped, nil
	}
	activity, detail, err := s.verifyTools(ctx, tools, spec)
	if activity == model.ActivityStopped || err != nil {
		return activity, err
	}
	return activity, fmt.Errorf("%s: %w", detail, ErrToolActivityUnverified)
}

func (s *Supervisor) recordLiveTools(loc ports.LogLocation, tools []string, members []procInfo) (model.ProcessActivity, error) {
	previous := len(tools)
	for _, member := range members {
		if tool, ok := s.daemonTool(member.Comm); ok {
			tools = addTool(tools, tool)
		}
	}
	if len(tools) > previous {
		if err := writeEvidence(loc, tools); err != nil {
			return model.ActivityUnverified, err
		}
	}
	return model.ActivityLive, nil
}

// verifyTools returns ActivityStopped only when every tool has at least one
// applicable check and every applicable check reports stopped. Otherwise it
// returns the first non-stopped verdict (live is kept, anything else is
// unverified), a description and any check error.
func (s *Supervisor) verifyTools(ctx context.Context, tools []string, spec ports.ProcessSpec) (model.ProcessActivity, string, error) {
	done := make(map[int]bool)
	for _, tool := range tools {
		relevant := false
		for i, check := range s.opts.ToolChecks {
			if !check.Applies(tool, spec) {
				continue
			}
			relevant = true
			if done[i] {
				continue
			}
			done[i] = true
			activity, err := check.Check(ctx, spec)
			if err != nil || activity != model.ActivityStopped {
				if activity != model.ActivityLive {
					activity = model.ActivityUnverified
				}
				return activity, fmt.Sprintf("%s check reported %s", tool, activity), err
			}
		}
		if !relevant {
			if server, probe := s.completionProbe(tools); probe != nil {
				return model.ActivityUnverified, server + " server verification requires a completed client", nil
			}
			return model.ActivityUnverified, fmt.Sprintf("%s: no tool check is configured", tool), nil
		}
	}
	return model.ActivityStopped, "", nil
}

// daemonTool returns the configured daemon tool that name (a path or a
// process command name) refers to.
func (s *Supervisor) daemonTool(name string) (string, bool) {
	base := filepath.Base(name)
	for _, tool := range s.opts.DaemonTools {
		if base == tool || strings.HasPrefix(base, tool+"-") {
			return tool, true
		}
	}
	return "", false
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
