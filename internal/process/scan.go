package process

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// The job scan looks for processes outside the identified session that may
// still work for a job: after an interruption before identity was saved, and
// for processes that left the session.
//
// Every child inherits the job marker (JobEnvVar) in its exec environment, and
// a readable environment decides membership. The kernel redacts the exec
// environment of Apple platform binaries (/bin/sh, /bin/sleep, xcodebuild and
// the tools it runs), returning only argv, and refuses it for some other
// processes. Marker absence from such an opaque environment proves nothing,
// so an opaque process counts as possibly belonging to the job unless OS
// evidence ties it to something else:
//
//   - a member of its session started before the job, so it joined no
//     session the job created;
//   - its parent chain reaches a process that started before the job (other
//     than launchd, and other than the job's own worker while no leader is
//     known), so it descends from an unrelated tree;
//   - a newer ancestor has a readable environment without the marker; or
//   - neither it nor any newer ancestor up to launchd has its working
//     directory inside the job directory.
//
// The job leader starts in the job directory, so a job process that is
// orphaned to launchd still matches unless every process on its chain left
// the directory. Unrelated system activity (launchd agents and XPC services
// start in "/", and user processes descend from older shells and apps) is
// excluded, so it does not block normal jobs.

// jobScan holds the inputs of one scan.
type jobScan struct {
	marker string
	since  startTime
	leader *model.ProcessIdentity // Known job leader, or nil.
	dirs   []string               // Job directory, as given and resolved.
	self   int

	byPID         map[int]procInfo
	envBuf        []byte
	envs          map[int]envState
	olderSessions map[int]bool
}

type envState int

const (
	envOpaque   envState = iota // Redacted, empty or unreadable.
	envMarked                   // Carries the job marker.
	envUnmarked                 // Readable without the job marker.
	envGone                     // Exited or exiting.
)

// scanResult lists marked processes and descriptions of opaque processes that
// could not be ruled out.
type scanResult struct {
	marked  []procInfo
	unknown []procInfo
	reasons []string
	// The same OS snapshot also includes JVMs predating this job. A warm
	// server retains its original marker even when a new client uses it.
	jvms []procInfo
}

func (r scanResult) describeUnknown() string {
	return strings.Join(r.reasons, ", ")
}

const helperExitGrace = 250 * time.Millisecond

// The same PID with a different kernel start time belongs to a later
// process. A change of name, parent, or environment proves no such thing.
func helperHasExited(p procInfo) (bool, error) {
	now, err := readProc(p.PID)
	if errors.Is(err, errNoProcess) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return now.Zombie || now.Start != p.Start, nil
}

// A detached helper can finish a little later than the client. Give it one
// short grace period after a normal exit, including a build failure. Elapsed time
// and loss of a marker do not prove exit. Check each original PID and start
// time, then repeat the scan to catch any new descendants.
func helpersExited(spec ports.ProcessSpec, since startTime, leader *model.ProcessIdentity, helpers []procInfo) bool {
	time.Sleep(helperExitGrace)
	for _, p := range helpers {
		if gone, err := helperHasExited(p); err != nil || !gone {
			return false
		}
	}
	again, err := scanJob(spec, since, leader)
	return err == nil && len(again.marked) == 0 && len(again.unknown) == 0
}

// scanJob finds the caller's live processes started no earlier than since
// that carry the job marker or may belong to the job. leader, when known,
// is the job's process identity.
func scanJob(spec ports.ProcessSpec, since startTime, leader *model.ProcessIdentity) (scanResult, error) {
	procs, err := listUser(os.Geteuid())
	if err != nil {
		return scanResult{}, err
	}
	all, err := listAll()
	if err != nil {
		return scanResult{}, err
	}
	size, err := argMax()
	if err != nil {
		return scanResult{}, err
	}
	dir := spec.Directory
	if spec.BuilderRoot != "" {
		dir = spec.BuilderRoot
	}
	dirs := jobDirs(dir)
	for _, output := range []string{spec.SlotOutputDir, spec.BazelOutputBase} {
		if output != "" {
			dirs = append(dirs, jobDirs(output)...)
		}
	}
	s := &jobScan{
		marker: JobEnvVar + "=" + spec.Log.JobID,
		since:  since,
		leader: leader,
		dirs:   dirs,
		self:   os.Getpid(),
		byPID:  make(map[int]procInfo, len(all)),
		envBuf: make([]byte, size),
		envs:   map[int]envState{},
	}
	for _, p := range all {
		s.byPID[p.PID] = p
	}
	var res scanResult
	for _, p := range procs {
		if !p.Zombie && p.Comm == "java" {
			res.jvms = append(res.jvms, p)
		}
		if p.Zombie || p.PID == s.self || p.Start.before(since) {
			continue
		}
		switch s.env(p) {
		case envMarked:
			res.marked = append(res.marked, p)
		case envOpaque:
			if reason := s.related(p); reason != "" {
				res.unknown = append(res.unknown, p)
				res.reasons = append(res.reasons, fmt.Sprintf("%d (%s): %s", p.PID, p.Comm, reason))
			}
		}
	}
	return res, nil
}

func jobDirs(dir string) []string {
	dirs := []string{filepath.Clean(dir)}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil && !slices.Contains(dirs, resolved) {
		dirs = append(dirs, resolved)
	}
	return dirs
}

func (s *jobScan) inJobDir(path string) bool {
	for _, d := range s.dirs {
		if path == d || d == "/" || strings.HasPrefix(path, d+"/") {
			return true
		}
	}
	return false
}

func (s *jobScan) env(p procInfo) envState {
	if st, ok := s.envs[p.PID]; ok {
		return st
	}
	st := envOpaque
	env, err := readExecEnv(p, s.envBuf)
	switch {
	case errors.Is(err, errNoProcess):
		st = envGone
	case err != nil || len(env) == 0:
	case slices.Contains(env, s.marker):
		st = envMarked
	default:
		st = envUnmarked
	}
	s.envs[p.PID] = st
	return st
}

func (s *jobScan) isLeader(p procInfo) bool {
	return s.leader != nil && p.PID == s.leader.PID && p.Start.String() == s.leader.StartID
}

func (s *jobScan) proc(pid int) (procInfo, bool) {
	if p, ok := s.byPID[pid]; ok {
		return p, true
	}
	p, err := readProc(pid)
	if err != nil {
		return procInfo{}, false
	}
	s.byPID[pid] = p
	return p, true
}

func (s *jobScan) olderSession(sid int) bool {
	if leader, ok := s.proc(sid); ok {
		return leader.Start.before(s.since)
	}
	if s.olderSessions == nil {
		s.olderSessions = make(map[int]bool)
		for _, p := range s.byPID {
			if p.Zombie || !p.Start.before(s.since) {
				continue
			}
			memberSID, err := processSession(p.PID)
			if err != nil || memberSID <= 0 || s.olderSessions[memberSID] {
				continue
			}
			// Confirm that getsid did not see a different owner of a reused PID.
			if current, err := readProc(p.PID); err == nil && current.Start == p.Start {
				s.olderSessions[memberSID] = true
			}
		}
	}
	return s.olderSessions[sid]
}

// related returns why an opaque process may belong to the job, or "" when OS
// evidence rules it out.
func (s *jobScan) related(p procInfo) string {
	sid, err := processSession(p.PID)
	if errors.Is(err, errNoProcess) {
		return ""
	}
	if err != nil {
		return fmt.Sprintf("session unreadable: %v", err)
	}
	if sid > 0 && sid != p.PID && s.olderSession(sid) {
		return "" // A session older than the job, which the job cannot join.
	}

	var chain []procInfo
	for c, depth := p, 0; ; depth++ {
		if s.isLeader(c) {
			return "descends from the job leader"
		}
		if c.PID <= 1 || depth > 256 {
			break
		}
		if c.PID == s.self {
			if s.leader == nil {
				break // Inspecting from the launching process itself.
			}
			return "" // Another child of this worker.
		}
		if c.Start.before(s.since) {
			return "" // Descends from a tree older than the job.
		}
		if c.PID != p.PID {
			switch s.env(c) {
			case envMarked:
				return fmt.Sprintf("descends from job process %d", c.PID)
			case envUnmarked:
				return ""
			}
		}
		chain = append(chain, c)
		parent, ok := s.proc(c.PPID)
		if !ok {
			break // The parent just exited; judge by what is known.
		}
		c = parent
	}
	for _, c := range chain {
		cwd, err := processCwd(c.PID)
		if errors.Is(err, errNoProcess) {
			continue
		}
		if err != nil {
			return fmt.Sprintf("working directory unreadable: %v", err)
		}
		if s.inJobDir(cwd) {
			if c.PID == p.PID {
				return "runs in the job directory"
			}
			return fmt.Sprintf("descends from process %d in the job directory", c.PID)
		}
	}
	return ""
}

// readExecEnv reads a process's exec environment. The kernel refuses while a
// process is exiting or between exec stages, so it retries briefly and
// returns errNoProcess for one that exited or is exiting, which can no longer
// do build work.
func readExecEnv(p procInfo, buf []byte) ([]string, error) {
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
