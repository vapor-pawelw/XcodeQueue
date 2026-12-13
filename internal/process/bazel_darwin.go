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
	"xcodequeue/internal/ports"
	"xcodequeue/internal/process/bazelrpc"
)

// A completed client can leave a warm Bazel server carrying XQ_JOB_ID
// in another session. Collect every candidate before touching any of them.
// Require a completed, nonblocking info request from each original server
// and repeat the process and server checks before returning the checkout.
func (s *Supervisor) checkBazel(ctx context.Context, c clientCompletion) error {
	spec, leader, scan := c.spec, c.leader, c.scan
	if spec.ClientExit == nil || leader == nil || leader.PID <= 1 || leader.GroupID != leader.PID ||
		len(scan.unknown) != 0 {
		return bazelrpc.ErrIdentity
	}
	exited := startTimeOf(spec.ClientExit.At)
	since, err := parseStartID(leader.StartID)
	if err != nil || exited.before(since) {
		return bazelrpc.ErrIdentity
	}
	for _, server := range scan.marked {
		if exited.before(server.Start) || server.Start.before(since) {
			return bazelrpc.ErrIdentity
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	before, err := s.bazelServers(ctx, spec, scan.marked)
	if err != nil && (!errors.Is(err, bazelrpc.ErrBusy) || len(before) == 0) {
		return err
	}
	code := spec.ClientExit.Code
	// After stopping a leftover group member, only a targeted recheck
	// can use a retired server's evidence. An empty scan is insufficient.
	if spec.ClientExit.RequireIdleServer {
		if code != 0 || len(before) == 0 && (c.onExit || spec.ClientExit.Recheck == nil) {
			return errors.New("no original Bazel server could confirm completion after group cleanup")
		}
		if hint := spec.ClientExit.Recheck; hint != nil && hint.BazelOutputBase != "" && len(before) != 0 {
			return errors.New("a Bazel server is still running. Recheck without --bazel-output-base")
		}
		for server := range before {
			if exited.before(server.Start) {
				return errors.New("a Bazel server started after client exit")
			}
		}
	}
	if len(before) == 0 {
		// On the normal exit path batch mode has no daemon to clear.
		if c.onExit {
			return ctx.Err()
		}
		if !spec.ClientExit.RequireIdleServer && !slices.Contains(c.tools, "bazel") && !slices.Contains(c.tools, "bazelisk") {
			return bazelrpc.ErrIdentity
		}
	}
	// 1 and 3 are completed build and test failures. An interruption (8)
	// or unknown result never authorizes a request.
	if code != 0 && code != 1 && code != 3 {
		return errors.New("Bazel client completion is uncertain")
	}
	// A client may still be closing its connection. Retry a busy verdict
	// once, never a changed identity or an invalid reply. A retry requires
	// exactly the original survivors and server records, even for warm JVMs.
	rescan := func() error {
		again, err := scanJob(spec, since, leader)
		if err != nil || len(again.unknown) != 0 || !slices.Equal(again.marked, scan.marked) {
			return errors.New("the job processes changed during the Bazel check")
		}
		after, err := s.bazelServers(ctx, spec, again.marked)
		if err != nil {
			return err
		}
		if !maps.Equal(before, after) {
			return errors.New("the Bazel servers changed during verification")
		}
		return nil
	}
	if spec.ClientExit.RequireIdleServer && len(before) == 0 {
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
	root := bazelBuilderRoot(spec)
	if ctx.Err() != nil || root == "" {
		return nil, bazelrpc.ErrIdentity
	}
	servers := make(map[procInfo]bazelrpc.Server)
	add := func(p procInfo) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		server, ok := bazelServer(spec, p)
		if !ok {
			return bazelrpc.ErrIdentity
		}
		servers[p] = server
		return nil
	}
	for _, p := range marked {
		if err := add(p); err != nil {
			return nil, err
		}
	}
	procs, err := listUser(os.Geteuid())
	if err != nil {
		return nil, bazelrpc.ErrIdentity
	}
	busy := false
	for _, p := range procs {
		if _, found := servers[p]; p.Zombie || found {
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
			return nil, bazelrpc.ErrIdentity
		}
		if cwd == root || strings.HasPrefix(cwd, root+"/") {
			if p.Comm != "java" {
				busy = true
				continue
			}
			if err := add(p); err != nil {
				return nil, err
			}
		}
	}
	if busy {
		return servers, bazelrpc.ErrBusy
	}
	return servers, nil
}

func bazelServer(spec ports.ProcessSpec, p procInfo) (bazelrpc.Server, bool) {
	if p.Comm != "java" || p.PPID != 1 || p.PGID != p.PID || p.Zombie || p.Exiting {
		return bazelrpc.Server{}, false
	}
	sid, err := processSession(p.PID)
	if err != nil || sid != p.PID {
		return bazelrpc.Server{}, false
	}
	size, err := argMax()
	if err != nil || size <= 0 {
		return bazelrpc.Server{}, false
	}
	buf := make([]byte, size)
	data, argc, err := execStrings(p.PID, buf)
	if err != nil || argc < 1 {
		return bazelrpc.Server{}, false
	}
	var argv []string
	for range argc {
		arg, rest, ok := bytes.Cut(data, []byte{0})
		if !ok {
			return bazelrpc.Server{}, false
		}
		argv = append(argv, string(arg))
		data = rest
	}
	executable, _, _ := bytes.Cut(buf[4:], []byte{0})
	cwd, err := processCwd(p.PID)
	if err != nil {
		return bazelrpc.Server{}, false
	}
	dir, ok := bazelServerDirectory(spec, p.PID, string(executable), cwd, argv)
	if !ok {
		return bazelrpc.Server{}, false
	}
	server, err := readBazelServerInfo(dir, p.PID)
	if now, readErr := readProc(p.PID); err != nil || readErr != nil || now != p {
		return bazelrpc.Server{}, false
	}
	return server, true
}

// bazelServerDirectory only accepts the embedded JVM of the installation linked
// from this output base. Match the kernel's full argv to Bazel's own server
// record. A name, parent, idle flag or stale PID file alone proves nothing.
func bazelServerDirectory(spec ports.ProcessSpec, pid int, executable, cwd string, argv []string) (string, bool) {
	if pid <= 1 || !filepath.IsAbs(executable) {
		return "", false
	}
	layout, ok := bazelServerLayout(spec, argv)
	if !ok || layout.workspace != cwd {
		return "", false
	}
	// The kernel may report /var while the installation uses /private/var.
	runningJava, err := filepath.EvalSymlinks(executable)
	if err != nil || runningJava != layout.java {
		return "", false
	}
	dir := filepath.Join(layout.output, "server")
	return dir, serverRecordMatches(dir, "server.pid.txt", strconv.Itoa(pid)) &&
		serverRecordMatches(dir, "cmdline", strings.Join(argv, "\x00"))
}

type bazelLayout struct {
	workspace, output, java string
}

// Live and retired servers must both belong to the registered builder
// and use the Bazel installation linked from this exact output base.
func bazelServerLayout(spec ports.ProcessSpec, argv []string) (bazelLayout, bool) {
	jar := slices.Index(argv, "-jar")
	if jar < 1 || jar+1 >= len(argv) {
		return bazelLayout{}, false
	}
	paths := make(map[string]string, 3)
	var product bool
	for _, arg := range argv[jar+2:] {
		key, value, _ := strings.Cut(arg, "=")
		switch key {
		case "--output_base", "--workspace_directory", "--install_base":
			if paths[key] != "" || !filepath.IsAbs(value) || filepath.Clean(value) != value || value == "/" {
				return bazelLayout{}, false
			}
			paths[key] = value
		case "--batch", "-jar":
			return bazelLayout{}, false
		case "--product_name":
			if product || value != "Bazel" {
				return bazelLayout{}, false
			}
			product = true
		}
	}
	workspace, output, install := paths["--workspace_directory"], paths["--output_base"], paths["--install_base"]
	if !product || len(paths) != 3 || argv[0] != "bazel("+filepath.Base(workspace)+")" ||
		argv[jar+1] != filepath.Join(install, "A-server.jar") {
		return bazelLayout{}, false
	}
	if info, err := os.Lstat(argv[jar+1]); err != nil || !info.Mode().IsRegular() {
		return bazelLayout{}, false
	}
	root := bazelBuilderRoot(spec)
	if root == "" {
		return bazelLayout{}, false
	}
	ws, err := filepath.EvalSymlinks(workspace)
	if err != nil || (ws != root && !strings.HasPrefix(ws, root+"/")) {
		return bazelLayout{}, false
	}
	java, err := filepath.EvalSymlinks(filepath.Join(install, "embedded_tools/jdk/bin/java"))
	if err != nil {
		return bazelLayout{}, false
	}
	base, err := filepath.EvalSymlinks(install)
	if err != nil {
		return bazelLayout{}, false
	}
	link, err := filepath.EvalSymlinks(filepath.Join(output, "install"))
	if err != nil || link != base {
		return bazelLayout{}, false
	}
	dir := filepath.Join(output, "server")
	server, err := os.Lstat(dir)
	if err != nil || !server.IsDir() {
		return bazelLayout{}, false
	}
	return bazelLayout{workspace: ws, output: output, java: java}, true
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
		return bazelrpc.Server{}, bazelrpc.ErrIdentity
	}
	defer d.Close()
	info, err := d.Stat(".")
	if err != nil || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0077 != 0 {
		return bazelrpc.Server{}, bazelrpc.ErrIdentity
	}
	const name = "server_info.rawproto"
	entry, err := d.Lstat(name)
	if err != nil || !entry.Mode().IsRegular() {
		return bazelrpc.Server{}, bazelrpc.ErrIdentity
	}
	f, err := d.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return bazelrpc.Server{}, bazelrpc.ErrIdentity
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil || !os.SameFile(stat, entry) || stat.Size() <= 0 || stat.Size() > 4096 ||
		stat.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) || stat.Mode().Perm()&0022 != 0 {
		return bazelrpc.Server{}, bazelrpc.ErrIdentity
	}
	data := make([]byte, stat.Size())
	if _, err := f.ReadAt(data, 0); err != nil {
		return bazelrpc.Server{}, bazelrpc.ErrIdentity
	}
	if latest, err := d.Lstat(name); err != nil || !os.SameFile(latest, entry) {
		return bazelrpc.Server{}, bazelrpc.ErrIdentity
	}
	current, err := os.Lstat(dir)
	if err != nil || !os.SameFile(info, current) {
		return bazelrpc.Server{}, bazelrpc.ErrIdentity
	}
	return bazelrpc.Parse(data, pid)
}
