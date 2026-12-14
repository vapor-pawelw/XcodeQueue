//go:build darwin

package process

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"xcodequeue/internal/fileid"
	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
	"xcodequeue/internal/process/bazelrpc"
)

// A completed client can leave a warm Bazel server carrying XQ_JOB_ID
// in another session. Collect every candidate before touching any of them.
// Require a completed, nonblocking info request from each original server
// and repeat the process and server checks before returning the checkout.
func (s *Supervisor) checkBazel(ctx context.Context, c clientCompletion) error {
	return s.verifyBazel(ctx, c, nil)
}

// An explicit diagnostic can only check the nonempty set of servers it
// just observed. Losing that set must never select batch or retired mode.
func (s *Supervisor) verifyBazel(ctx context.Context, c clientCompletion, expected map[procInfo]bazelrpc.Server) error {
	spec, leader, scan := c.spec, c.leader, c.scan
	if spec.ClientExit == nil || leader == nil || leader.PID <= 1 || leader.GroupID != leader.PID ||
		len(scan.unknown) != 0 {
		return checkCompletion
	}
	exited := startTimeOf(spec.ClientExit.At)
	since, err := parseStartID(leader.StartID)
	if err != nil || exited.before(since) {
		return checkClientTime
	}
	code := spec.ClientExit.Code
	xcodeFailure := model.IsXcodeBuildExit65(spec.Argv, code)
	hasHelpers := false
	for _, p := range scan.marked {
		if exited.before(p.Start) || p.Start.before(since) {
			return checkSurvivorTime
		}
		hasHelpers = hasHelpers || p.Comm != "java"
	}
	// A completed test can leave both the warm JVM and short-lived
	// helpers. Wait only in the supervising worker, before any RPC. A
	// recheck or recovery must still give an immediate verdict on survivors.
	original := expected
	if hasHelpers && c.onExit && (code == 0 || xcodeFailure) {
		scan, original, err = s.awaitBazelHelpers(ctx, c, since)
		if err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	before, err := s.bazelServers(ctx, spec, scan.marked)
	if err != nil && (!errors.Is(err, bazelrpc.ErrBusy) || len(before) == 0) {
		return err
	}
	if original != nil && (len(original) == 0 || !maps.Equal(original, before)) {
		return checkServerChanged
	}
	// Preserve the ordinary batch path at normal exit. Never use an
	// empty scan as a fallback after signalling a remaining group member.
	if len(before) == 0 && c.onExit && !spec.ClientExit.RequireIdleServer {
		return ctx.Err()
	}
	// A normal Xcode exit says nothing about a nested Bazel invocation.
	// Verify the actual client, then require positive proof from the
	// original JVM. Only a targeted recheck may use retirement evidence.
	if xcodeFailure && (!launchMatches(spec.Log, *leader) || !recordedBazelClient(c.tools)) {
		return checkClientEvidence
	}
	requireServer := spec.ClientExit.RequireIdleServer || xcodeFailure
	if requireServer {
		if code != 0 && !xcodeFailure {
			return checkCompletion
		}
		if len(before) == 0 && (c.onExit || spec.ClientExit.Recheck == nil) {
			return errors.New("no original Bazel server could confirm completion after group cleanup")
		}
		if hint := spec.ClientExit.Recheck; hint != nil && hint.Provided() && len(before) != 0 {
			return errors.New("a Bazel server is still running. Check the live server without output base options")
		}
		for server := range before {
			if exited.before(server.Start) {
				return errors.New("a Bazel server started after client exit")
			}
		}
	} else if len(before) == 0 && !recordedBazelClient(c.tools) {
		return checkClientEvidence
	}
	// 1 and 3 are completed Bazel build and test failures. Exit 65 is
	// specific to the outer Xcode invocation, never a Bazel result.
	if code != 0 && code != 1 && code != 3 && !xcodeFailure {
		return errors.New("Bazel client completion is uncertain")
	}
	// A client may still be closing its connection. Retry a busy verdict
	// once, never a changed identity or an invalid reply. A retry requires
	// exactly the original survivors and server records, even for warm JVMs.
	rescan := func() error {
		again, err := scanJob(spec, since, leader)
		if err != nil || len(again.unknown) != 0 || !slices.Equal(again.marked, scan.marked) {
			return checkRescan
		}
		after, err := s.bazelServers(ctx, spec, again.marked)
		if err != nil {
			return err
		}
		if !maps.Equal(before, after) {
			return checkServerSet
		}
		return nil
	}
	if requireServer && len(before) == 0 {
		return checkRetiredBazel(ctx, c, since, rescan)
	}
	if err == nil {
		err = probeBazelServers(ctx, before)
	}
	if c.onExit && errors.Is(err, bazelrpc.ErrBusy) {
		if c.note != nil {
			c.note("Bazel is busy, checking the same server again in %s", helperExitGrace)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(helperExitGrace):
		}
		if err := rescan(); err != nil {
			return err
		}
		err = probeBazelServers(ctx, before)
	}
	if err != nil {
		return err
	}
	if err := rescan(); err != nil {
		return err
	}
	for proc, server := range before {
		if _, err := bazelSockets(proc, server.Address(), netip.AddrPort{}); err != nil {
			return err
		}
	}
	if ctx.Err() == nil && c.note != nil && len(before) > 0 {
		c.note("verified idle Bazel server activity via the command lock")
	}
	return ctx.Err()
}

func recordedBazelClient(tools []string) bool {
	return slices.Contains(tools, "bazel") || slices.Contains(tools, "bazelisk")
}

// Keep the slot occupied for at most this long while extra processes exit
// naturally. The timeout is a refusal, never evidence of completion.
const bazelHelperGrace = 10 * time.Second

func (s *Supervisor) awaitBazelHelpers(ctx context.Context, c clientCompletion, since startTime) (scanResult, map[procInfo]bazelrpc.Server, error) {
	var jvms, helpers []procInfo
	for _, p := range c.scan.marked {
		if p.Comm == "java" {
			jvms = append(jvms, p)
		} else if _, client := s.daemonTool(p.Comm); client {
			return scanResult{}, nil, checkNonJava
		} else {
			helpers = append(helpers, p)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, bazelHelperGrace)
	defer cancel()
	// Pin the entire set of live server identities and records, including
	// warm JVMs without this job's marker. Do not query their command locks
	// while a helper is still active.
	original, err := s.bazelServers(ctx, c.spec, jvms)
	if err != nil {
		return scanResult{}, nil, err
	}
	if len(original) == 0 {
		return scanResult{}, nil, checkNonJava
	}
	exited := startTimeOf(c.spec.ClientExit.At)
	for p := range original {
		if exited.before(p.Start) {
			return scanResult{}, nil, checkSurvivorTime
		}
	}
	if c.note != nil {
		noun := "processes"
		if len(helpers) == 1 {
			noun = "process"
		}
		c.note("waiting for %d additional job %s to exit before verifying Bazel (up to %s)", len(helpers), noun, bazelHelperGrace)
	}
	if err := waitForBazelHelpers(ctx, helpers); err != nil {
		return scanResult{}, nil, err
	}
	again, err := scanJob(c.spec, since, c.leader)
	if err != nil || len(again.unknown) != 0 || !slices.Equal(jvms, again.marked) {
		return scanResult{}, nil, checkProcessesChanged
	}
	if members, err := liveMembers(c.leader); err != nil || len(members) != 0 {
		return scanResult{}, nil, checkProcessesChanged
	}
	if err := ctx.Err(); err != nil {
		return scanResult{}, nil, err
	}
	return again, original, nil
}

func waitForBazelHelpers(ctx context.Context, helpers []procInfo) error {
	// Look up just the original identities, not the whole process table,
	// during the wait. Once an identity is gone it cannot return.
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for _, p := range helpers {
		for {
			gone, err := helperHasExited(p)
			if err != nil {
				return checkProcessList
			}
			if gone {
				break
			}
			select {
			case <-ctx.Done():
				return checkNonJava
			case <-ticker.C:
			}
		}
	}
	return ctx.Err()
}

func probeBazelServers(ctx context.Context, servers map[procInfo]bazelrpc.Server) error {
	for proc, server := range servers {
		conn, err := connectBazel(ctx, proc, server.Address())
		if err != nil {
			return err
		}
		if err := server.Check(ctx, conn); err != nil {
			return err
		}
	}
	return ctx.Err()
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
	if spec.BuilderIdentity.Inode != 0 {
		info, err := os.Stat(root)
		if err != nil {
			return ""
		}
		if id, err := fileid.Of(info); err != nil || id != spec.BuilderIdentity {
			return ""
		}
	}
	return root
}

// A workspace can have several output bases. A warm JVM from a previous
// invocation won't carry this job's marker. Check every marked survivor,
// plus each client or JVM in this checkout, against its own server record.
func (s *Supervisor) bazelServers(ctx context.Context, spec ports.ProcessSpec, marked []procInfo) (map[procInfo]bazelrpc.Server, error) {
	servers := make(map[procInfo]bazelrpc.Server)
	busy := false
	err := s.visitBazelProcesses(ctx, spec, marked, func(p procInfo, marked bool) error {
		if !marked && p.Comm != "java" {
			busy = true
			return nil
		}
		server, err := bazelServer(spec, p)
		if err != nil {
			return err
		}
		servers[p] = server
		return nil
	})
	if err != nil {
		return nil, err
	}
	if busy {
		return servers, bazelrpc.ErrBusy
	}
	return servers, nil
}

// Share precisely the same candidate set with passive diagnosis. A marked
// helper outside the builder still matters, as does a warm, unmarked JVM.
func (s *Supervisor) visitBazelProcesses(ctx context.Context, spec ports.ProcessSpec, marked []procInfo, visit func(procInfo, bool) error) error {
	root := bazelBuilderRoot(spec)
	if root == "" {
		return checkBuilder
	}
	seen := make(map[procInfo]bool, len(marked))
	for _, p := range marked {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := visit(p, true); err != nil {
			return err
		}
		seen[p] = true
	}
	procs, err := listUser(os.Geteuid())
	if err != nil {
		return checkProcessList
	}
	for _, p := range procs {
		if p.Zombie || seen[p] {
			continue
		}
		if _, client := s.daemonTool(p.Comm); !client && p.Comm != "java" {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		cwd, err := processCwd(p.PID)
		if errors.Is(err, errNoProcess) {
			continue
		}
		if err != nil {
			return checkProcessCwd
		}
		if cwd == root || strings.HasPrefix(cwd, root+"/") {
			if err := visit(p, false); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

// Match the live JVM to its own files without reading the RPC connection
// record. Only the canonical base directory is useful after a shutdown.
func verifiedBazelDirectory(spec ports.ProcessSpec, p procInfo) (string, error) {
	switch {
	case p.Comm != "java":
		return "", checkNonJava
	case p.Zombie || p.Exiting:
		return "", checkServerState
	case p.PPID != 1:
		return "", checkServerParent
	case p.PGID != p.PID:
		return "", checkServerGroup
	}
	sid, err := processSession(p.PID)
	if err != nil || sid != p.PID {
		return "", checkServerSession
	}
	size, err := argMax()
	if err != nil || size <= 0 {
		return "", checkServerArgs
	}
	buf := make([]byte, size)
	data, argc, err := execStrings(p.PID, buf)
	if err != nil || argc < 1 {
		return "", checkServerArgs
	}
	var argv []string
	for range argc {
		arg, rest, ok := bytes.Cut(data, []byte{0})
		if !ok {
			return "", checkServerArgs
		}
		argv = append(argv, string(arg))
		data = rest
	}
	executable, _, _ := bytes.Cut(buf[4:], []byte{0})
	cwd, err := processCwd(p.PID)
	if err != nil {
		return "", checkProcessCwd
	}
	return bazelServerDirectory(spec, p.PID, string(executable), cwd, argv)
}

func bazelServer(spec ports.ProcessSpec, p procInfo) (bazelrpc.Server, error) {
	dir, err := verifiedBazelDirectory(spec, p)
	if err != nil {
		return bazelrpc.Server{}, err
	}
	server, err := readBazelServerInfo(dir, p.PID)
	if err != nil {
		return bazelrpc.Server{}, err
	}
	if now, readErr := readProc(p.PID); readErr != nil || now != p {
		return bazelrpc.Server{}, checkServerChanged
	}
	return server, nil
}

// bazelServerDirectory only accepts the embedded JVM of the installation linked
// from this output base. Match the kernel's full argv to Bazel's own server
// record. A name, parent, idle flag or stale PID file alone proves nothing.
func bazelServerDirectory(spec ports.ProcessSpec, pid int, executable, cwd string, argv []string) (string, error) {
	if pid <= 1 || !filepath.IsAbs(executable) {
		return "", checkExecutable
	}
	layout, err := bazelServerLayout(spec, argv)
	if err != nil {
		return "", err
	}
	if layout.workspace != cwd {
		return "", checkWorkspaceCwd
	}
	// The kernel may report /var while the installation uses /private/var.
	runningJava, err := filepath.EvalSymlinks(executable)
	if err != nil || runningJava != layout.java {
		return "", checkJavaPath
	}
	dir := filepath.Join(layout.output, "server")
	if !serverRecordMatches(dir, "server.pid.txt", strconv.Itoa(pid)) {
		return "", checkPIDRecord
	}
	if !serverRecordMatches(dir, "cmdline", strings.Join(argv, "\x00")) {
		return "", checkArgvRecord
	}
	return dir, nil
}

type bazelLayout struct {
	workspace, output, java string
}

// Live and retired servers must both belong to the registered builder
// and use the Bazel installation linked from this exact output base.
func bazelServerLayout(spec ports.ProcessSpec, argv []string) (bazelLayout, error) {
	jar := slices.Index(argv, "-jar")
	if jar < 1 || jar+1 >= len(argv) {
		return bazelLayout{}, checkJarFlag
	}
	paths := make(map[string]string, 3)
	var product bool
	for _, arg := range argv[jar+2:] {
		key, value, _ := strings.Cut(arg, "=")
		switch key {
		case "--output_base", "--workspace_directory", "--install_base":
			if paths[key] != "" || !filepath.IsAbs(value) || filepath.Clean(value) != value || value == "/" {
				return bazelLayout{}, checkLayoutFlags
			}
			paths[key] = value
		case "--batch", "-jar":
			return bazelLayout{}, checkLayoutFlags
		case "--product_name":
			if product || value != "Bazel" {
				return bazelLayout{}, checkProduct
			}
			product = true
		}
	}
	workspace, output, install := paths["--workspace_directory"], paths["--output_base"], paths["--install_base"]
	switch {
	case !product:
		return bazelLayout{}, checkProduct
	case len(paths) != 3:
		return bazelLayout{}, checkLayoutFlags
	case argv[0] != "bazel("+filepath.Base(workspace)+")":
		return bazelLayout{}, checkArgv0
	case argv[jar+1] != filepath.Join(install, "A-server.jar"):
		return bazelLayout{}, checkJar
	}
	if info, err := os.Lstat(argv[jar+1]); err != nil || !info.Mode().IsRegular() {
		return bazelLayout{}, checkJar
	}
	root := bazelBuilderRoot(spec)
	if root == "" {
		return bazelLayout{}, checkBuilder
	}
	ws, err := filepath.EvalSymlinks(workspace)
	if err != nil || (ws != root && !strings.HasPrefix(ws, root+"/")) {
		return bazelLayout{}, checkWorkspace
	}
	java, err := filepath.EvalSymlinks(filepath.Join(install, "embedded_tools/jdk/bin/java"))
	if err != nil {
		return bazelLayout{}, checkJava
	}
	base, err := filepath.EvalSymlinks(install)
	if err != nil {
		return bazelLayout{}, checkInstall
	}
	link, err := filepath.EvalSymlinks(filepath.Join(output, "install"))
	if err != nil || link != base {
		return bazelLayout{}, checkInstall
	}
	dir := filepath.Join(output, "server")
	server, err := os.Lstat(dir)
	if err != nil || !server.IsDir() {
		return bazelLayout{}, checkServerDir
	}
	return bazelLayout{workspace: ws, output: output, java: java}, nil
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

// Use the atomic ServerInfo published for local Bazel clients. The
// record never leaves memory. Only the authenticated response from the
// socket owned by this exact JVM may satisfy its check.
func readBazelServerInfo(dir string, pid int) (bazelrpc.Server, error) {
	d, err := os.OpenRoot(dir)
	if err != nil {
		return bazelrpc.Server{}, checkServerDir
	}
	defer d.Close()
	info, err := d.Stat(".")
	if err != nil || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0077 != 0 {
		return bazelrpc.Server{}, checkServerOwner
	}
	const name = "server_info.rawproto"
	entry, err := d.Lstat(name)
	if err != nil || !entry.Mode().IsRegular() {
		return bazelrpc.Server{}, checkServerInfo
	}
	f, err := d.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return bazelrpc.Server{}, checkServerInfo
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil || !os.SameFile(stat, entry) {
		return bazelrpc.Server{}, checkServerInfoChange
	}
	if stat.Size() <= 0 || stat.Size() > 4096 {
		return bazelrpc.Server{}, checkServerInfoSize
	}
	if stat.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) || stat.Mode().Perm()&0022 != 0 {
		return bazelrpc.Server{}, checkServerInfoOwner
	}
	data := make([]byte, stat.Size())
	if _, err := f.ReadAt(data, 0); err != nil {
		return bazelrpc.Server{}, checkServerInfoRead
	}
	if latest, err := d.Lstat(name); err != nil || !os.SameFile(latest, entry) {
		return bazelrpc.Server{}, checkServerInfoChange
	}
	current, err := os.Lstat(dir)
	if err != nil || !os.SameFile(info, current) {
		return bazelrpc.Server{}, checkServerInfoChange
	}
	server, err := bazelrpc.Parse(data, pid)
	if err != nil {
		return bazelrpc.Server{}, checkServerInfoParse
	}
	return server, nil
}
