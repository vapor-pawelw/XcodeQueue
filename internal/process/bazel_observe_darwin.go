package process

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
	"xcodequeue/internal/process/bazelrpc"
)

// ObserveBazel never updates tool evidence. The default report checks
// only local records. Contacting live servers requires explicit opt-in.
func (s *Supervisor) ObserveBazel(ctx context.Context, spec ports.ProcessSpec, leader model.ProcessIdentity, message string, opts ports.BazelDiagnosticOptions) ports.BazelReport {
	r := ports.BazelReport{AtExit: bazelExitReason(message), Platform: "darwin/" + runtime.GOARCH}
	if opts.ProbeIdle {
		r.IdleProbe = "not_attempted"
	}
	// Older workers stored one generic mismatch. Their log may still
	// distinguish an extra process from a JVM after both have exited.
	var logged map[int]string
	if tail, err := (Logs{MaxBytes: 64 << 10}).Tail(ctx, spec.Log, 200); err == nil {
		r.LogSurvivors, logged = loggedBazelSurvivors(tail)
	}
	if release, err := syscall.Sysctl("kern.osrelease"); err == nil {
		if major, err := strconv.ParseUint(strings.SplitN(release, ".", 2)[0], 10, 8); err == nil {
			r.Platform += fmt.Sprintf("/%d", major)
		}
	}
	since, err := parseStartID(leader.StartID)
	if err != nil || spec.ClientExit == nil || len(spec.Argv) == 0 || startTimeOf(spec.ClientExit.At).before(since) {
		r.Observation = "client_completion"
		return r
	}
	r.LaunchMatches = launchMatches(spec.Log, leader)
	tools, err := readEvidence(spec.Log)
	if err != nil {
		r.Observation = "tool_record_unreadable"
		return r
	}
	r.ClientRecorded = recordedBazelClient(tools)
	if tool, ok := s.daemonTool(spec.Argv[0]); ok {
		tools = addTool(tools, tool)
	}
	if _, probe := s.completionProbe(tools); probe == nil {
		r.Observation = "no_bazel_probe"
		return r
	}
	if bazelBuilderRoot(spec) == "" {
		r.Observation = string(checkBuilder)
		return r
	}
	members, err := liveMembers(&leader)
	if err != nil {
		r.Observation = "group_unreadable"
		return r
	}
	r.GroupMembers = len(members)
	scan, err := scanJob(spec, since, &leader)
	if err != nil {
		r.Observation = "scan_unavailable"
		return r
	}
	r.Marked, r.Unknown = len(scan.marked), len(scan.unknown)
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	servers := s.observeBazelCandidates(ctx, spec, since, scan.marked, logged, &r)
	switch {
	case r.GroupMembers != 0:
		r.Observation = "group_active"
	case r.Unknown != 0:
		r.Observation = "unattributed_process"
	case r.Observation == "no_live_candidates" && spec.ClientExit.NeedsServerProof():
		if !r.LaunchMatches || !r.ClientRecorded {
			r.OutputBase = string(checkClientEvidence)
		} else {
			r.OutputBase = observeBazelBase(ctx, spec, since, opts.BazelLocation, &r)
		}
	case opts.Provided():
		r.OutputBase = "not_used"
	}
	if opts.ProbeIdle && r.Observation == "live_records_match" && !opts.Provided() {
		c := clientCompletion{spec: spec, leader: &leader, tools: tools, scan: scan}
		r.IdleProbe = s.probeObservedBazel(ctx, c, since, r.LaunchMatches, servers)
	}
	return r
}

// Do not contact a later JVM, fall back to another output base, retry a
// busy command or take a retired server's startup lock. A positive result
// is only a point-in-time diagnosis, never authority to restore a slot.
func (s *Supervisor) probeObservedBazel(ctx context.Context, c clientCompletion, since startTime, launchMatches bool, servers map[procInfo]bazelrpc.Server) string {
	if !launchMatches || c.leader == nil {
		return "launch_mismatch"
	}
	exit := c.spec.ClientExit
	if exit == nil || exit.Recheck != nil || c.onExit || len(servers) == 0 ||
		!model.MayCheckDaemonExit(exit.Code) {
		return "not_attempted"
	}
	for proc := range servers {
		if startTimeOf(exit.At).before(proc.Start) {
			return "replacement_server"
		}
	}
	// Candidate inspection can be slow. Refresh process evidence before
	// the command instead of relying on the earlier passive report.
	if members, err := liveMembers(c.leader); err != nil || len(members) != 0 {
		return "group_changed"
	}
	scan, err := scanJob(c.spec, since, c.leader)
	if err != nil || len(scan.unknown) != 0 || !slices.Equal(scan.marked, c.scan.marked) {
		return "processes_changed"
	}
	if err := s.verifyBazel(ctx, c, servers); err != nil {
		return bazelReason(err)
	}
	return "idle_confirmed"
}

// Continue after a mismatch to distinguish a rejected server from an
// additional helper. A parent relationship is context, never a clearance.
func (s *Supervisor) observeBazelCandidates(ctx context.Context, spec ports.ProcessSpec, since startTime, marked []procInfo, logged map[int]string, r *ports.BazelReport) map[procInfo]bazelrpc.Server {
	const limit = 16
	var parents []int
	servers := make(map[procInfo]bazelrpc.Server)
	exited := startTimeOf(spec.ClientExit.At)
	err := s.visitBazelProcesses(ctx, spec, marked, func(p procInfo, marked bool) error {
		if len(r.Candidates) >= limit {
			r.Omitted++
			return nil
		}
		c := ports.BazelCandidate{Source: "builder", Kind: bazelProcessKind(p.Comm), Started: "during_job"}
		if marked {
			c.Source = "job_marker"
		}
		switch {
		case p.Start.before(since):
			c.Started = "before_job"
		case exited.before(p.Start):
			c.Started = "after_exit"
		}
		// A later process can reuse a logged PID. Only correlate a live
		// job marker that already existed when the client exited.
		c.ExitLogMatch = marked && c.Started == "during_job" && logged[p.PID] == c.Kind
		if !marked && p.Comm != "java" {
			c.Check = "client_present"
		} else {
			server, err := bazelServer(spec, p)
			if err == nil {
				servers[p] = server
				_, err = bazelSockets(p, server.Address(), netip.AddrPort{})
			}
			c.Check = bazelReason(err)
			if marked && err != nil {
				c.WorkerFlag = hasBazelWorkerFlag(p)
			}
		}
		if r.Observation == "" {
			switch {
			case marked && c.Started == "after_exit":
				r.Observation = string(checkSurvivorTime)
			case c.Check != "matched":
				r.Observation = c.Check
			case spec.ClientExit.NeedsServerProof() && c.Started == "after_exit":
				r.Observation = "replacement_server"
			}
		}
		parents = append(parents, p.PPID)
		r.Candidates = append(r.Candidates, c)
		return nil
	})
	for i, pid := range parents {
		for server := range servers {
			if server.PID == pid {
				r.Candidates[i].ServerChild = true
				break
			}
		}
	}
	if err != nil {
		r.Observation = bazelReason(err)
	}
	if r.Observation != "" {
		return nil
	}
	switch {
	case r.Omitted != 0:
		r.Observation = "partial_observation"
	case len(r.Candidates) == 0:
		r.Observation = "no_live_candidates"
	default:
		r.Observation = "live_records_match"
	}
	return servers
}

// Only known categories leave this process. A name or flag is a hint for
// diagnosing a refusal. Neither is used by the completion probe.
func bazelProcessKind(name string) string {
	switch name {
	case "SWBBuildService", "XCBBuildService", "ibtoold", "ibtool", "actool":
		return name
	case "java", "bazel", "bazelisk", "steve", "xcodebuild", "xctest", "swift-frontend", "swiftc", "clang":
		return name
	case "swift_worker", "swift-worker":
		return "swift_worker"
	case "sh", "bash", "zsh":
		return "shell"
	case "sandbox-exec", "process-wrapper":
		return "sandbox"
	default:
		return "other"
	}
}

func hasBazelWorkerFlag(p procInfo) bool {
	size, err := argMax()
	if err != nil || size <= 0 {
		return false
	}
	data, argc, err := execStrings(p.PID, make([]byte, size))
	if err != nil {
		return false
	}
	for range argc {
		arg, rest, ok := bytes.Cut(data, []byte{0})
		if !ok {
			break
		}
		if string(arg) == "--persistent_worker" {
			now, err := readProc(p.PID)
			return err == nil && now == p
		}
		data = rest
	}
	return false
}

// A job can write arbitrary text, including an imitation of a worker note.
// Keep PIDs local to correlate at most five hints from describe(). Only
// fixed categories and a match flag may enter the report, never verification.
func loggedBazelSurvivors(tail []byte) ([]string, map[int]string) {
	const prefix = "[xq] processes outside the process group are still running: "
	i := bytes.LastIndex(tail, []byte(prefix))
	if i < 0 {
		return nil, nil
	}
	line, _, _ := strings.Cut(string(tail[i+len(prefix):]), "\n")
	var kinds []string
	byPID := make(map[int]string)
	for token := range strings.SplitSeq(line, ", ") {
		if len(kinds) == 5 {
			break
		}
		number, rest, ok := strings.Cut(token, " (")
		pid, err := strconv.ParseUint(number, 10, 32)
		if !ok || err != nil || pid <= 1 || !strings.HasSuffix(rest, ")") {
			return nil, nil
		}
		kind := bazelProcessKind(strings.TrimSuffix(rest, ")"))
		kinds = append(kinds, kind)
		byPID[int(pid)] = kind
	}
	return kinds, byPID
}

// A historical block can outlive its JVM. Read the same files as recheck,
// but only ask the OS about contention. Never take the Bazel startup lock.
func observeBazelBase(ctx context.Context, spec ports.ProcessSpec, since startTime, hint ports.BazelLocation, report *ports.BazelReport) string {
	base, err := locateBazelBase(ctx, spec, since, hint)
	if err != nil {
		return bazelReason(err)
	}
	report.WorkerRecord = base.receipt.kind()
	lock, err := os.OpenFile(filepath.Join(base.path, "lock"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "startup_record_unavailable"
	}
	defer lock.Close()
	fl := syscall.Flock_t{Type: syscall.F_RDLCK, Len: 1}
	if err := syscall.FcntlFlock(lock.Fd(), syscall.F_GETLK, &fl); err != nil {
		return "startup_lock_unavailable"
	}
	if fl.Type != syscall.F_UNLCK {
		return "startup_busy"
	}
	evidence, err := retiredBazelEvidence(spec, base, lock, since)
	var mismatch *clientRecordMismatch
	if !evidence.lock.modified.IsZero() {
		mismatch = bazelClientWindow(evidence.lock.modified, since, spec.ClientExit.At)
	} else {
		errors.As(err, &mismatch)
	}
	if mismatch != nil {
		report.ClientRecordIssue = mismatch.issue
		report.ClientRecordOffsetMS = mismatch.offsetMS
	}
	if err != nil {
		return bazelReason(err)
	}
	return "retired_records_match"
}
