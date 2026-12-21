package process

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// Diagnostic codes reported in model.ProcessResult.
const (
	DiagGroupAlive       = "process_group_alive"
	DiagEscapedProcesses = model.DiagEscapedProcesses
	DiagToolUnverified   = model.DiagToolUnverified
	DiagInspectionFailed = "process_inspection_failed"
	DiagIdentityFailed   = "process_identity_failed"
	DiagLogWriteFailed   = "log_write_failed"
	DiagTerminatedSignal = "terminated_by_signal"
)

type handle struct {
	s    *Supervisor
	spec ports.ProcessSpec
	cmd  *exec.Cmd
	out  *os.File
	log  *logWriter

	identity model.ProcessIdentity
	start    startTime // Kernel start time; zero if it could not be read.
	started  time.Time
	mono     time.Time // Monotonic launch time for the run deadline.

	lastOutput atomic.Pointer[time.Time]

	// Daemon tools observed in the session or group and the first failure to
	// record them as durable evidence. Only touched by the supervise goroutine.
	daemonTools   []string
	evidenceErr   error
	bazelLocation []byte // Retain a verified location across slow group cleanup.

	mu       sync.Mutex
	reason   model.StopReason
	exitedAt *time.Time // Published by supervise on a natural leader exit.
	abortMsg string
	stopReq  chan struct{}
	stopping chan struct{}
	done     chan struct{}
	result   model.ProcessResult
	err      error
}

var _ ports.ProcessHandle = (*handle)(nil)

func newHandle(s *Supervisor, spec ports.ProcessSpec, cmd *exec.Cmd, out *os.File, log *logWriter, started time.Time) *handle {
	return &handle{
		s: s, spec: spec, cmd: cmd, out: out, log: log,
		started:  started.UTC(),
		mono:     time.Now(),
		stopReq:  make(chan struct{}),
		stopping: make(chan struct{}),
		done:     make(chan struct{}),
	}
}

func (h *handle) Identity() model.ProcessIdentity { return h.identity }
func (h *handle) StartedAt() time.Time            { return h.started }
func (h *handle) Stopping() <-chan struct{}       { return h.stopping }
func (h *handle) Done() <-chan struct{}           { return h.done }

func (h *handle) LastOutputAt() *time.Time {
	if t := h.lastOutput.Load(); t != nil {
		c := *t
		return &c
	}
	return nil
}

func (h *handle) RequestStop() { h.requestStop(model.StopRequested) }

func (h *handle) requestStop(reason model.StopReason) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.reason != "" || h.abortMsg != "" || h.exitedAt != nil {
		return
	}
	h.reason = reason
	close(h.stopReq)
}

// abort stops the child without a stop reason after a supervision failure.
func (h *handle) abort(msg string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.reason != "" || h.abortMsg != "" || h.exitedAt != nil {
		return
	}
	h.abortMsg = msg
	close(h.stopReq)
}

func (h *handle) Wait() (model.ProcessResult, error) {
	<-h.done
	return h.result, h.err
}

func (h *handle) now() time.Time { return h.s.opts.Now().UTC() }

func (h *handle) supervise() {
	opts := h.s.opts
	pid := h.identity.PID

	leaderDone := make(chan struct{})
	var exitedAt time.Time
	go func() {
		if err := waitExit(pid); err != nil {
			// Fall back to polling for the zombie, still without reaping.
			for {
				p, err := readProc(pid)
				if errors.Is(err, errNoProcess) || (err == nil && p.Zombie) {
					break
				}
				time.Sleep(opts.PollPeriod)
			}
		}
		exitedAt = h.now()
		close(leaderDone)
	}()
	readerDone := make(chan struct{})
	go h.copyOutput(readerDone)

	var deadline <-chan time.Time
	if h.spec.RunTimeout > 0 {
		timer := time.NewTimer(h.spec.RunTimeout - time.Since(h.mono))
		defer timer.Stop()
		deadline = timer.C
	}
	sample := time.NewTicker(opts.SamplePeriod)
	defer sample.Stop()

	stoppedLive := false
wait:
	for {
		select {
		case <-leaderDone:
			h.mu.Lock()
			h.exitedAt = &exitedAt
			h.mu.Unlock()
			break wait
		case <-h.stopReq:
			stoppedLive = true
			close(h.stopping)
			h.mu.Lock()
			if h.reason != "" {
				h.log.note("stopping: %s", h.reason)
			} else {
				h.log.note("stopping: %s", h.abortMsg)
			}
			h.mu.Unlock()
			break wait
		case <-deadline:
			h.requestStop(model.StopTimedOut)
		case <-sample.C:
			h.sampleDaemons()
		}
	}

	var errs []error
	var diag *model.Diagnostic
	setDiag := func(code, format string, args ...any) {
		if diag == nil {
			diag = &model.Diagnostic{Code: code, Message: fmt.Sprintf(format, args...)}
		}
	}
	activity := model.ActivityStopped
	unverified := func(code, format string, args ...any) {
		activity = model.ActivityUnverified
		setDiag(code, format, args...)
	}

	// Record daemon tools still present before anything is signalled.
	h.sampleDaemons()

	// Stop the remaining session and group, which also covers leftovers after
	// a natural leader exit.
	remaining, signalledMembers, termErr := h.terminate()
	if termErr != nil {
		errs = append(errs, termErr)
		unverified(DiagInspectionFailed, "could not inspect the process group: %v", termErr)
	} else if len(remaining) > 0 {
		unverified(DiagGroupAlive, "%d processes in group %d survived SIGKILL", len(remaining), h.identity.GroupID)
		h.log.note("process group %d did not terminate: %s", h.identity.GroupID, describe(remaining))
	}

	result := model.ProcessResult{}
	signaled := false
	select {
	case <-leaderDone:
	case <-time.After(opts.KillPeriod):
	}
	select {
	case <-leaderDone:
		var ws syscall.WaitStatus
		if _, err := syscall.Wait4(pid, &ws, 0, nil); err != nil {
			errs = append(errs, fmt.Errorf("reap process %d: %w", pid, err))
			unverified(DiagInspectionFailed, "could not collect the exit status: %v", err)
		} else if ws.Exited() {
			code := ws.ExitStatus()
			result.ExitCode = &code
		} else if ws.Signaled() {
			signaled = true
			h.log.note("process terminated by signal %v", ws.Signal())
		}
		h.cmd.Process.Release()
		t := exitedAt
		result.ExitedAt = &t
	default:
		unverified(DiagGroupAlive, "process %d did not exit after SIGKILL", pid)
	}

	h.mu.Lock()
	reason, abortMsg := h.reason, h.abortMsg
	h.mu.Unlock()
	if abortMsg != "" {
		errs = append(errs, errors.New(abortMsg))
		unverified(DiagIdentityFailed, "%s", abortMsg)
	}

	// Processes that inherited the job marker, or may belong to the job, but
	// left the session.
	var escaped, unknown []procInfo
	since := h.start
	var leader *model.ProcessIdentity
	if since == (startTime{}) {
		since = startTimeOf(h.mono.Add(-time.Second))
	} else {
		leader = &h.identity
	}
	scan, err := scanJob(h.spec, since, leader)
	if err != nil {
		errs = append(errs, err)
		unverified(DiagInspectionFailed, "could not scan for escaped processes: %v", err)
	}
	for _, p := range scan.marked {
		if !containsPID(remaining, p.PID) {
			escaped = append(escaped, p)
		}
	}
	for _, p := range scan.unknown {
		if !containsPID(remaining, p.PID) {
			unknown = append(unknown, p)
		}
	}
	// A detached client can appear only in the final marker scan. Keep
	// its tool evidence even if it exits before the next inspection.
	h.recordDaemons(escaped)
	if !stoppedLive && !signaled && reason == "" && diag == nil && result.ExitCode != nil && leader != nil {
		h.recordBazelUse(scan, exitedAt)
	}
	tools := slices.Clone(h.daemonTools)
	if tool, ok := h.s.daemonTool(h.spec.Argv[0]); ok {
		tools = addTool(tools, tool)
	}
	// Sending a signal to a leftover helper does not mean the leader was
	// interrupted. It does mean we need a positive tool verdict even when
	// no marked process remains, e.g. a warm JVM started by an earlier job.
	needsToolCheck := stoppedLive || signaled || signalledMembers
	if !stoppedLive && !signaled && reason == "" && diag == nil &&
		h.evidenceErr == nil && leader != nil && result.ExitCode != nil {
		spec := h.spec
		spec.ClientExit = &ports.ClientExit{At: exitedAt, Code: *result.ExitCode, RequireIdleServer: signalledMembers}
		completion := clientCompletion{spec: spec, leader: leader, tools: tools, scan: scan, onExit: true, note: h.log.note}
		server, probe := h.s.completionProbe(tools)
		switch {
		case !signalledMembers && len(tools) == 0 && len(escaped)+len(unknown) != 0 && h.s.canWaitForOpaque(unknown):
			if completion.helpersExited(since) {
				h.log.note("verified helper exit after client exit %d", *result.ExitCode)
				escaped, unknown = nil, nil
			}
		case probe != nil && ((!signalledMembers && len(unknown) == 0) || model.MayCheckDaemonExit(spec.ClientExit.Code)):
			// A warm server still carries the job marker from its first
			// invocation, even if the new client used it for this build.
			needsToolCheck = false // Use the built-in verdict for this case.
			// A server can retire while its helpers are still draining.
			// Retain the verified location in memory before the first wait.
			// Only a refusal needs a durable record.
			if spec.ClientExit.NeedsServerProof() {
				h.captureBazelLocation()
			}
			if err := probe(context.Background(), completion); err == nil {
				escaped, unknown = nil, nil
			} else {
				h.log.note("%s completion check: %v", server, err)
				if spec.ClientExit.NeedsServerProof() {
					h.saveBazelLocation()
				}
				if signalledMembers {
					unverified(DiagToolUnverified, "the command exited with code %d, but after group cleanup XQ could not confirm an idle server: %v", *result.ExitCode, err)
				} else if len(escaped) == 0 || spec.ClientExit.NeedsServerProof() {
					// Keep the daemon obligation in queue state. If the private
					// tool record is lost after a failed build, a later empty
					// process scan cannot turn it into a helper-only recheck.
					unverified(model.DiagServerUnverified, "could not verify that all %s clients and servers in the builder are idle: %v", server, err)
				} else {
					// Keep the reason after the survivors disappear. The ordinary
					// escaped-process diagnostic below would otherwise replace it.
					unverified(DiagEscapedProcesses, "processes outside the command group at exit: %s. %s completion check: %v", describe(escaped), server, err)
				}
			}
		}
	}
	if len(escaped) > 0 {
		// Independently observed activity; no tool verdict can clear it.
		unverified(DiagEscapedProcesses, "processes left the process group and are still running: %s", describe(escaped))
		h.log.note("processes outside the process group are still running: %s", describe(escaped))
	}
	if len(unknown) > 0 {
		unverified(DiagEscapedProcesses, "processes that may belong to the job are running outside the process group: %s", scan.describeUnknown())
		h.log.note("processes that may belong to the job are running outside the process group: %s", scan.describeUnknown())
	}
	if h.evidenceErr != nil {
		errs = append(errs, h.evidenceErr)
		if diag != nil && diag.Code == DiagEscapedProcesses {
			diag = nil
		}
		unverified(DiagInspectionFailed, "could not record daemon tool evidence: %v", h.evidenceErr)
	}
	// A daemon client that ran to completion means its server finished the
	// command. One that was stopped, killed or left behind may not have.
	if len(tools) > 0 && needsToolCheck {
		ctx, cancel := context.WithTimeout(context.Background(), opts.TermPeriod)
		toolActivity, detail, err := h.s.verifyTools(ctx, tools, h.spec)
		cancel()
		if toolActivity != model.ActivityStopped {
			// A normally exiting wrapper may still have left a client that
			// needed a signal. Preserve that stronger uncertainty on disk.
			if diag != nil && diag.Code == DiagEscapedProcesses {
				diag = nil
			}
			if err != nil {
				unverified(DiagToolUnverified, "daemon tool interrupted, %s: %v", detail, err)
			} else {
				unverified(DiagToolUnverified, "daemon tool interrupted, %s", detail)
			}
			h.log.note("daemon tool activity is unverified: %s", detail)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}

	// Drain output that is already buffered, then stop reading even if an
	// escaped process still holds the pipe.
	select {
	case <-readerDone:
	case <-time.After(opts.DrainPeriod):
	}
	h.out.Close()
	<-readerDone
	if err := h.log.close(); err != nil {
		setDiag(DiagLogWriteFailed, "%v", err)
	}
	if signaled {
		setDiag(DiagTerminatedSignal, "the process was terminated by a signal")
	}
	if diag == nil && reason == "" && result.ExitCode != nil && *result.ExitCode == 65 {
		diag = xcodeFileListDiagnostic(h.spec.Log)
	}

	result.LastOutputAt = h.LastOutputAt()
	result.StopReason = reason
	result.Activity = activity
	result.Diagnostic = diag
	h.result = result
	h.err = errors.Join(errs...)
	close(h.done)
}

func (h *handle) copyOutput(done chan<- struct{}) {
	defer close(done)
	buf := make([]byte, 32<<10)
	for {
		n, err := h.out.Read(buf)
		if n > 0 {
			t := h.now()
			h.lastOutput.Store(&t)
			h.log.Write(buf[:n])
		}
		if err != nil {
			return
		}
	}
}

// members lists live processes in the child's session or group. It does not
// check the start discriminator because the supervisor holds the unreaped
// leader, which reserves its PID as group and session ID.
func (h *handle) members() ([]procInfo, error) {
	group, err := listGroup(h.identity.GroupID)
	if err != nil {
		return nil, err
	}
	session, err := listSession(h.identity.PID)
	if err != nil {
		return nil, err
	}
	var live []procInfo
	for _, p := range append(group, session...) {
		if !p.Zombie && !containsPID(live, p.PID) {
			live = append(live, p)
		}
	}
	return live, nil
}

// terminate signals the session's groups with SIGINT, SIGTERM and SIGKILL,
// waiting for each to take effect, and returns processes still alive and
// whether any signal was needed.
func (h *handle) terminate() ([]procInfo, bool, error) {
	opts := h.s.opts
	steps := []struct {
		sig  syscall.Signal
		wait time.Duration
	}{
		{syscall.SIGINT, opts.GracePeriod},
		{syscall.SIGTERM, opts.TermPeriod},
		{syscall.SIGKILL, opts.KillPeriod},
	}
	var lastErr error
	check := func() ([]procInfo, bool) {
		live, err := h.members()
		lastErr = err
		return live, err == nil && len(live) == 0
	}
	live, empty := check()
	if empty {
		return nil, false, nil
	}
	h.mu.Lock()
	leftovers := h.exitedAt != nil && h.reason == "" && h.abortMsg == ""
	h.mu.Unlock()
	if leftovers && lastErr == nil {
		// Give short-lived helpers a chance to exit normally. Never defer
		// an explicit stop or timeout. Only a fresh empty group scan
		// eliminates the need for signals.
		// A JVM can retire before a leftover helper responds to SIGTERM.
		// Capture its location before the final scan of signal targets.
		h.captureBazelLocation()
		until := time.Now().Add(helperExitGrace)
		for lastErr == nil && time.Now().Before(until) {
			h.recordDaemons(live)
			time.Sleep(min(opts.PollPeriod, time.Until(until)))
			live, empty = check()
			if empty {
				h.log.note("remaining group members exited without signals")
				return nil, false, nil
			}
		}
		h.recordDaemons(live)
		h.log.note("stopping %d processes left after exit: %s", len(live), describe(live))
	}
	for _, step := range steps {
		h.signal(step.sig, signalGroups(h.identity.GroupID, live, leftovers && lastErr == nil))
		end := time.Now().Add(step.wait)
		for time.Now().Before(end) {
			time.Sleep(opts.PollPeriod)
			var ok bool
			if live, ok = check(); ok {
				return nil, true, nil
			}
		}
	}
	return live, true, lastErr
}

// The unreaped leader reserves its group even after a normal exit.
// On macOS signalling a group containing only that zombie can return EPERM.
// Keep the original target on explicit stops and inconclusive scans.
func signalGroups(leader int, live []procInfo, onlySurvivors bool) []int {
	var groups []int
	if !onlySurvivors {
		groups = append(groups, leader)
	}
	for _, p := range live {
		if p.PGID > 0 && !containsInt(groups, p.PGID) {
			groups = append(groups, p.PGID)
		}
	}
	if len(groups) == 0 {
		return []int{leader}
	}
	return groups
}

func (h *handle) signal(sig syscall.Signal, groups []int) {
	h.log.note("sending %v to process groups %v", sig, groups)
	for _, g := range groups {
		if err := syscall.Kill(-g, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
			h.log.note("signal %v to group %d failed: %v", sig, g, err)
		}
	}
}

// sampleDaemons records daemon tools running in the session or group. A newly
// seen tool is written to the job's durable evidence before it is relied on,
// so a later supervisor's Inspect cannot miss it after a crash or restart.
func (h *handle) sampleDaemons() {
	live, err := h.members()
	if err != nil {
		return
	}
	h.recordDaemons(live)
}

func (h *handle) recordDaemons(live []procInfo) {
	added := false
	for _, p := range live {
		if tool, ok := h.s.daemonTool(p.Comm); ok && !slices.Contains(h.daemonTools, tool) {
			h.daemonTools = addTool(h.daemonTools, tool)
			added = true
			h.log.note("daemon tool %s detected in process %d", tool, p.PID)
		}
	}
	if added {
		h.persistTools()
	}
}

func (h *handle) persistTools() {
	if err := writeEvidence(h.spec.Log, h.daemonTools); err != nil && h.evidenceErr == nil {
		h.evidenceErr = err
	}
}

func containsPID(procs []procInfo, pid int) bool {
	for _, p := range procs {
		if p.PID == pid {
			return true
		}
	}
	return false
}

func containsInt(values []int, v int) bool {
	for _, x := range values {
		if x == v {
			return true
		}
	}
	return false
}

func describe(procs []procInfo) string {
	s := ""
	for i, p := range procs {
		if i > 0 {
			s += ", "
		}
		if i == 5 {
			return s + fmt.Sprintf("and %d more", len(procs)-i)
		}
		s += fmt.Sprintf("%d (%s)", p.PID, p.Comm)
	}
	return s
}
