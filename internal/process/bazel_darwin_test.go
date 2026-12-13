//go:build darwin

package process

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"xcodequeue/internal/fileid"
	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

func TestBazelServerIdentity(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	builder := filepath.Join(root, "builder")
	ws := filepath.Join(builder, "workspace")
	install, output := filepath.Join(root, "install"), filepath.Join(root, "output base")
	java := filepath.Join(install, "embedded_tools/jdk/bin/java")
	jar := filepath.Join(install, "A-server.jar")
	dir := filepath.Join(output, "server")
	for _, path := range []string{ws, dir, filepath.Dir(java), builder + "-other"} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(java, "")
	write(jar, "")
	if err := os.Symlink(install, filepath.Join(output, "install")); err != nil {
		t.Fatal(err)
	}
	spec := ports.ProcessSpec{Directory: filepath.Join(ws, "nested"), BuilderRoot: builder}
	args := []string{"bazel(workspace)", "-jar", jar, "--idle_server_tasks", "--max_idle_secs=10800",
		"--output_base=" + output, "--workspace_directory=" + ws, "--install_base=" + install, "--product_name=Bazel"}
	pidFile := filepath.Join(dir, "server.pid.txt")
	cmdline := filepath.Join(dir, "cmdline")
	write(pidFile, "222")
	matchBazelServer := func(spec ports.ProcessSpec, pid int, executable, cwd string, argv []string) bool {
		got, ok := bazelServerDirectory(spec, pid, executable, cwd, argv)
		return ok && got == dir
	}
	match := func(argv []string) bool {
		write(cmdline, strings.Join(argv, "\x00"))
		return matchBazelServer(spec, 222, java, ws, argv)
	}
	if !match(args) {
		t.Fatal("expected a matching embedded JVM, builder, server and kernel record")
	}
	// The kernel can keep the exec spelling (/var/tmp/...), while the
	// installation path resolves through /private/var/tmp. Only the same
	// existing embedded Java executable can match across the alias.
	installAlias := filepath.Join(root, "install-alias")
	if err := os.Symlink(install, installAlias); err != nil {
		t.Fatal(err)
	}
	aliasArgs := slices.Clone(args)
	aliasArgs[2] = filepath.Join(installAlias, "A-server.jar")
	aliasArgs[7] = "--install_base=" + installAlias
	write(cmdline, strings.Join(aliasArgs, "\x00"))
	spelling := filepath.Join(installAlias, "embedded_tools/jdk/bin/java")
	if !matchBazelServer(spec, 222, spelling, ws, aliasArgs) {
		t.Fatal("expected equivalent symlinked JVM and install paths to match")
	}
	write(cmdline, strings.Join(args, "\x00"))
	if !matchBazelServer(spec, 222, spelling, ws, args) {
		t.Error("kernel spelling of the same Java executable was rejected")
	}
	if err := os.Remove(installAlias); err != nil {
		t.Fatal(err)
	}
	if matchBazelServer(spec, 222, spelling, ws, args) {
		t.Error("accepted a missing executable alias")
	}
	write(filepath.Join(root, "other-java"), "")
	if err := os.Symlink(filepath.Join(root, "other-java"), installAlias); err != nil {
		t.Fatal(err)
	}
	if matchBazelServer(spec, 222, installAlias, ws, args) {
		t.Error("a different executable was accepted after resolving an alias")
	}
	if matchBazelServer(spec, 223, java, ws, args) || matchBazelServer(spec, 222, java, builder, args) ||
		matchBazelServer(spec, 222, "/other/java", ws, args) {
		t.Fatal("accepted inconsistent server, working directory or JVM")
	}
	info, err := os.Stat(builder)
	if err != nil {
		t.Fatal(err)
	}
	spec.BuilderIdentity, err = fileid.Of(info)
	if err != nil || !match(args) {
		t.Fatalf("registered builder rejected: %v", err)
	}
	replaced := spec
	replaced.BuilderIdentity.Inode++
	if matchBazelServer(replaced, 222, java, ws, args) {
		t.Fatal("accepted a different checkout at the same path")
	}
	other := ports.ProcessSpec{BuilderRoot: builder + "-other"}
	if matchBazelServer(other, 222, java, ws, args) {
		t.Fatal("wrong checkout was accepted")
	}
	noIdle := slices.Clone(args)
	noIdle[3] = "--noidle_server_tasks"
	if !match(noIdle) || !match(slices.Delete(slices.Clone(args), 3, 4)) {
		t.Error("identifying the server should not require idle tasks")
	}
	for i, replacement := range map[int]string{
		0: "bazel(other)", 1: "-cp", 2: "/other/A-server.jar",
		5: "--output_base=relative", 6: "--workspace_directory=/", 7: "--install_base=/unknown",
		8: "--product_name=other",
	} {
		argv := slices.Clone(args)
		argv[i] = replacement
		if match(argv) {
			t.Errorf("accepted mismatched startup argument %s", replacement)
		}
	}
	for _, extra := range []string{"--batch", args[5], args[6], args[7], args[8]} {
		if match(append(slices.Clone(args), extra)) {
			t.Errorf("accepted duplicate or conflicting startup argument %s", extra)
		}
	}
	write(cmdline, "old server")
	if matchBazelServer(spec, 222, java, ws, args) {
		t.Fatal("accepted a different command record")
	}
	if err := os.Rename(pidFile, pidFile+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(pidFile+".old", pidFile); err != nil {
		t.Fatal(err)
	}
	if match(args) {
		t.Fatal("followed a symlink in the server record")
	}
}

func TestBazelRecheckRequiresPositiveEvidence(t *testing.T) {
	s := New(Options{})
	t0 := time.Now()
	leader := &model.ProcessIdentity{PID: 20, GroupID: 20, StartID: startTimeOf(t0).String()}
	spec := ports.ProcessSpec{BuilderRoot: t.TempDir()}
	_, verify := s.completionProbe([]string{"bazel"})
	if verify == nil {
		t.Fatal("no Bazel completion probe")
	}
	c := clientCompletion{leader: leader, tools: []string{"bazel"}, spec: spec}
	// Even an empty scan and an observed daemon tool do not establish that
	// a cancelled or interrupted job completed its work.
	if verify(t.Context(), c) == nil {
		t.Fatal("cleared without a successful exit")
	}
	c.spec.ClientExit = &ports.ClientExit{At: t0}
	for _, code := range []int{2, 8, 130, 143} {
		c.spec.ClientExit.Code = code
		if verify(t.Context(), c) == nil {
			t.Errorf("cleared unsuccessful or interrupted exit %d", code)
		}
	}
	c.spec.ClientExit.Code = 0
	for _, tools := range [][]string{nil, {"steve"}, {"other"}, {"bazel", "other"}} {
		c.tools = tools
		if _, check := s.completionProbe(tools); check != nil && check(t.Context(), c) == nil {
			t.Fatalf("cleared without direct Bazel evidence: %q", tools)
		}
	}
	c.tools = []string{"bazel"}
	for _, scan := range []scanResult{
		{unknown: []procInfo{{}}},
		{marked: []procInfo{{}, {}}},
		{marked: []procInfo{{Comm: "java", Start: startTimeOf(t0.Add(time.Second))}}},
	} {
		c.scan = scan
		if verify(t.Context(), c) == nil {
			t.Fatalf("cleared ambiguous evidence: %+v", scan)
		}
	}
	custom := New(Options{ToolChecks: []ToolCheck{&fakeCheck{tool: "bazel", activity: model.ActivityLive}}})
	if _, check := custom.completionProbe([]string{"bazel"}); check != nil {
		t.Fatal("overrode a custom tool check")
	}
}

func TestPostExitCleanupCannotBeClearedByAnEmptyScan(t *testing.T) {
	s := New(Options{})
	spec := newSpec(t, []string{"bazel", "test"})
	start := time.Now()
	leader := &model.ProcessIdentity{PID: 20, GroupID: 20, StartID: startTimeOf(start).String()}
	spec.ClientExit = &ports.ClientExit{At: start, RequireIdleServer: true}
	for _, onExit := range []bool{false, true} {
		if s.checkBazel(t.Context(), clientCompletion{spec: spec, leader: leader, tools: []string{"bazel"}, onExit: onExit}) == nil {
			t.Errorf("missing JVM cleared the tool block (onExit=%v)", onExit)
		}
	}
	// Also check the recovery fallback. If the launcher was a wrapper
	// and its daemon evidence is missing, never default to stopped.
	for _, exe := range []string{"bazel", "wrapper"} {
		spec.Argv[0] = exe
		got, err := s.Inspect(t.Context(), leader, spec)
		if got != model.ActivityUnverified || !errors.Is(err, ErrToolActivityUnverified) {
			t.Errorf("empty scan for %s: %v, %v", exe, got, err)
		}
	}
}

func TestBazelPrivateServerRecord(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "server")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(dir, "server_info.rawproto")
	const data = "\x08\x2a\x12\x0e127.0.0.1:8001\x1a\x03req\x22\x03res"
	if err := os.WriteFile(name, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readBazelServerInfo(dir, 42); err != nil {
		t.Fatal(err)
	}
	refuse := func(reason string) {
		t.Helper()
		if _, err := readBazelServerInfo(dir, 42); err == nil {
			t.Errorf("accepted %s", reason)
		}
	}
	chmod := func(path string, mode os.FileMode) {
		t.Helper()
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
	chmod(dir, 0755)
	refuse("shared directory")
	chmod(dir, 0700)
	chmod(name, 0664)
	refuse("shared writable record")
	chmod(name, 0600)
	if err := os.Rename(name, name+".old"); err != nil {
		t.Fatal(err)
	}
	refuse("missing record")
	if err := os.Symlink(filepath.Base(name)+".old", name); err != nil {
		t.Fatal(err)
	}
	refuse("symlinked record")
}
