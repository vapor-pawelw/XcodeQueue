//go:build darwin

package process

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// A completed Bazel client can leave its server carrying XQ_JOB_ID in a
// separate session. Verify every such server twice, with a fresh job scan
// between observations. On a later inspection the server may have exited.
// Never start a client, read RPC cookies or send a signal.
func (s *Supervisor) bazelFinished(ctx context.Context, spec ports.ProcessSpec, leader *model.ProcessIdentity, tools []string, scan scanResult, onExit bool) bool {
	if ctx.Err() != nil || spec.ClientExit == nil || leader == nil || leader.PID <= 1 || leader.GroupID != leader.PID ||
		len(scan.unknown) != 0 || !s.bazelClient(tools) {
		return false
	}
	exited := spec.ClientExit.At
	since, err := parseStartID(leader.StartID)
	if err != nil || startTimeOf(exited).before(since) {
		return false
	}
	for _, server := range scan.marked {
		if startTimeOf(exited).before(server.Start) || server.Start.before(since) {
			return false
		}
	}
	before, ok := s.idleBazelServers(ctx, spec, scan.marked)
	if !ok {
		return false
	}
	// If XQ stopped a member of the client's group, an empty process
	// scan cannot establish that the work it handed off was completed.
	// Require a real server that already existed when the client exited.
	// A later JVM in the checkout cannot vouch for the previous one.
	if spec.ClientExit.RequireIdleServer {
		if spec.ClientExit.Code != 0 || len(before) == 0 {
			return false
		}
		for server := range before {
			if startTimeOf(exited).before(server.Start) {
				return false
			}
		}
	}
	// A client that just exited without any survivors (including batch
	// mode) needs no exception. When revisiting an existing block, require
	// a recorded Bazel client or an independently identified server.
	if len(before) == 0 && onExit {
		return true
	}
	if len(before) == 0 && !slices.Contains(tools, "bazel") && !slices.Contains(tools, "bazelisk") {
		return false
	}
	// Bazel reports a build failure with 1 and failed tests with 3. Treat
	// those as completed work only with direct evidence of a client or
	// server. A warm invocation can finish between two client samples.
	// Never infer completion from an interruption (8) or another code.
	code := spec.ClientExit.Code
	if code != 0 && code != 1 && code != 3 {
		return false
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(75 * time.Millisecond):
	}
	again, err := scanJob(spec, since, leader)
	if err != nil || len(again.unknown) != 0 || !slices.Equal(again.marked, scan.marked) {
		return false
	}
	after, ok := s.idleBazelServers(ctx, spec, again.marked)
	return ok && maps.Equal(before, after) && ctx.Err() == nil
}

func bazelBuilderRoot(spec ports.ProcessSpec) string {
	root := spec.BuilderRoot
	if root == "" {
		root = spec.Directory
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil || !filepath.IsAbs(root) || root == "/" {
		return ""
	}
	return root
}

// A workspace can have several output bases. A warm JVM from a previous
// invocation won't carry this job's marker. Check every marked survivor,
// plus each client or JVM in this checkout, against its own server record.
func (s *Supervisor) idleBazelServers(ctx context.Context, spec ports.ProcessSpec, marked []procInfo) (map[procInfo]uint64, bool) {
	root := bazelBuilderRoot(spec)
	if root == "" {
		return nil, false
	}
	idle := make(map[procInfo]uint64)
	for _, p := range marked {
		if ctx.Err() != nil {
			return nil, false
		}
		thread := bazelIdleThread(spec, p)
		if thread == 0 {
			return nil, false
		}
		idle[p] = thread
	}
	procs, err := listUser(os.Geteuid())
	if err != nil {
		return nil, false
	}
	for _, p := range procs {
		if p.Zombie || idle[p] != 0 {
			continue
		}
		if _, client := s.daemonTool(p.Comm); !client && p.Comm != "java" {
			continue
		}
		cwd, err := processCwd(p.PID)
		if errors.Is(err, errNoProcess) {
			continue
		}
		if err != nil || ctx.Err() != nil {
			return nil, false
		}
		if cwd == root || strings.HasPrefix(cwd, root+"/") {
			thread := bazelIdleThread(spec, p)
			if thread == 0 {
				return nil, false
			}
			idle[p] = thread
		}
	}
	return idle, true
}

func bazelIdleThread(spec ports.ProcessSpec, p procInfo) uint64 {
	if p.Comm != "java" || p.PPID != 1 || p.PGID != p.PID || p.Zombie || p.Exiting {
		return 0
	}
	sid, err := processSession(p.PID)
	if err != nil || sid != p.PID {
		return 0
	}
	size, err := argMax()
	if err != nil || size <= 0 {
		return 0
	}
	buf := make([]byte, size)
	data, argc, err := execStrings(p.PID, buf)
	if err != nil || argc < 1 {
		return 0
	}
	var argv []string
	for range argc {
		arg, rest, ok := bytes.Cut(data, []byte{0})
		if !ok {
			return 0
		}
		argv = append(argv, string(arg))
		data = rest
	}
	executable, _, _ := bytes.Cut(buf[4:], []byte{0})
	cwd, err := processCwd(p.PID)
	if err != nil || !matchBazelServer(spec, p.PID, string(executable), cwd, argv) {
		return 0
	}
	thread := idleTaskThread(p.PID)
	if now, err := readProc(p.PID); err != nil || now != p {
		return 0
	}
	return thread
}

// matchBazelServer only accepts the embedded JVM of the installation linked
// from this output base. Match the kernel's full argv to Bazel's own server
// record. A name, parent, idle flag or stale PID file alone proves nothing.
func matchBazelServer(spec ports.ProcessSpec, pid int, executable, cwd string, argv []string) bool {
	jar := slices.Index(argv, "-jar")
	if pid <= 1 || jar < 1 || jar+1 >= len(argv) {
		return false
	}
	paths := make(map[string]string, 3)
	var idle, product bool
	for _, arg := range argv[jar+2:] {
		key, value, _ := strings.Cut(arg, "=")
		switch key {
		case "--output_base", "--workspace_directory", "--install_base":
			if paths[key] != "" || !filepath.IsAbs(value) || filepath.Clean(value) != value || value == "/" {
				return false
			}
			paths[key] = value
		case "--idle_server_tasks":
			if idle || arg != key {
				return false
			}
			idle = true
		case "--noidle_server_tasks", "--batch", "-jar":
			return false
		case "--product_name":
			if product || value != "Bazel" {
				return false
			}
			product = true
		}
	}
	workspace, output, install := paths["--workspace_directory"], paths["--output_base"], paths["--install_base"]
	if !idle || !product || len(paths) != 3 || argv[0] != "bazel("+filepath.Base(workspace)+")" ||
		argv[jar+1] != filepath.Join(install, "A-server.jar") {
		return false
	}
	if info, err := os.Lstat(argv[jar+1]); err != nil || !info.Mode().IsRegular() {
		return false
	}
	root := bazelBuilderRoot(spec)
	if root == "" {
		return false
	}
	ws, err := filepath.EvalSymlinks(workspace)
	if err != nil || ws != cwd || (ws != root && !strings.HasPrefix(ws, root+"/")) {
		return false
	}
	// Darwin can report the exec path with its original /var spelling
	// while the installation resolves through /private/var.
	if !filepath.IsAbs(executable) {
		return false
	}
	java, err := filepath.EvalSymlinks(filepath.Join(install, "embedded_tools/jdk/bin/java"))
	runningJava, runningJavaErr := filepath.EvalSymlinks(executable)
	if err != nil || runningJavaErr != nil || java != runningJava {
		return false
	}
	base, err := filepath.EvalSymlinks(install)
	if err != nil {
		return false
	}
	link, err := filepath.EvalSymlinks(filepath.Join(output, "install"))
	if err != nil || link != base {
		return false
	}
	dir := filepath.Join(output, "server")
	server, err := os.Lstat(dir)
	if err != nil || !server.IsDir() {
		return false
	}
	return serverRecordMatches(dir, "server.pid.txt", strconv.Itoa(pid)) &&
		serverRecordMatches(dir, "cmdline", strings.Join(argv, "\x00"))
}

func serverRecordMatches(dir, name, want string) bool {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != int64(len(want)) {
		return false
	}
	buf := make([]byte, len(want))
	_, err = f.ReadAt(buf, 0)
	return err == nil && string(buf) == want
}

// From Darwin's sys/proc_info.h. PROC_PIDLISTTHREADS returns pthread
// identifiers, paired with PROC_PIDTHREADINFO (not PIDTHREADID64INFO).
const (
	procPIDThreadInfo  = 5
	procPIDListThreads = 6
	threadInfoSize     = 112
	threadNameOffset   = 48
)

func pidInfo(pid, flavor int, arg uint64, buf []byte) int {
	n, _, errno := syscall.Syscall6(syscall.SYS_PROC_INFO, procInfoCallPIDInfo,
		uintptr(pid), uintptr(flavor), uintptr(arg), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if errno != 0 || n > uintptr(len(buf)) {
		return 0
	}
	return int(n)
}

// Bazel's CommandManager creates IdleTaskManager only with no commands in
// flight. It shuts the executor down and awaits its termination before
// registering the next command. The client's output-base lock, in contrast,
// is released as soon as the RPC starts. A missing idle thread is inconclusive.
func idleTaskThread(pid int) uint64 {
	var ids [4096]uint64
	buf := unsafe.Slice((*byte)(unsafe.Pointer(&ids[0])), len(ids)*8)
	n := pidInfo(pid, procPIDListThreads, 0, buf)
	if n == 0 || n == len(buf) || n%8 != 0 {
		return 0
	}
	for _, tid := range ids[:n/8] {
		var info [threadInfoSize]byte
		if pidInfo(pid, procPIDThreadInfo, tid, info[:]) != len(info) {
			continue // Threads may exit between enumeration and lookup.
		}
		name, _, _ := bytes.Cut(info[threadNameOffset:], []byte{0})
		if string(name) == "Java: idle-server-tasks-0" {
			return tid
		}
	}
	return 0
}
