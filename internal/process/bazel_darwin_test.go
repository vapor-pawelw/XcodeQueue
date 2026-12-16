//go:build darwin

package process

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"xcodequeue/internal/fileid"
	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
	"xcodequeue/internal/process/bazelrpc"
)

func TestBazelHelperWaitRequiresEveryOriginalIdentityToExit(t *testing.T) {
	// No Bazel installation needed. A renamed or reparented process with
	// the original start time still holds the checkout.
	live, err := readProc(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	live.Comm = "former-name"
	live.PPID = 1
	earlier := live
	earlier.Start.Sec--
	if err := waitForBazelHelpers(t.Context(), []procInfo{earlier}); err != nil {
		t.Fatal("a reused PID is a different process", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if err := waitForBazelHelpers(ctx, []procInfo{earlier, live}); !errors.Is(err, checkNonJava) {
		t.Fatal("timeout cleared a live helper", err)
	}
	if err := waitForBazelHelpers(t.Context(), []procInfo{{PID: -1}}); !errors.Is(err, checkProcessList) {
		t.Fatal("unreadable identity counted as gone", err)
	}
	cmd := exec.CommandContext(t.Context(), "/bin/sleep", "0.12")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	child, err := readProc(cmd.Process.Pid)
	if err != nil {
		_ = cmd.Wait()
		t.Fatal(err)
	}
	ctx, stop := context.WithTimeout(t.Context(), 3*time.Second)
	defer stop()
	// A zombie has already stopped. Do not reap it before the check.
	waitErr := waitForBazelHelpers(ctx, []procInfo{child})
	if err := cmd.Wait(); err != nil || waitErr != nil {
		t.Fatal("natural helper exit was not confirmed", err, waitErr)
	}
	if err := waitForBazelHelpers(ctx, []procInfo{child}); err != nil {
		t.Fatal("a reaped helper was counted as alive", err)
	}
}

func TestBazelReportOnlyEmitsFixedCategories(t *testing.T) {
	prefix := "[xq] processes outside the process group are still running: "
	for _, test := range []struct {
		text string
		want []string
	}{
		{"private output", nil},
		{prefix + "123 (SWBBuildService), 456 (XCBBuildService), 789 (ibtoold), 900 (SWBBuildServiceX)", []string{"SWBBuildService", "XCBBuildService", "ibtoold", "other"}},
		{prefix + "123 (java), 456 (private-label)\nprivate output", []string{"java", "other"}},
		{prefix + "1 (java)", nil},
		{prefix + "invalid (java)", nil},
		{prefix + "100 (java), 101 (swift-worker), 102 (sh), 103 (bazel), 104 (secret), and 99 more", []string{"java", "swift_worker", "shell", "bazel", "other"}},
		{prefix + "222 (private)\n" + prefix + "333 (xctest)", []string{"xctest"}},
	} {
		if got, _ := loggedBazelSurvivors([]byte(test.text)); !slices.Equal(got, test.want) {
			t.Errorf("survivor hints %v, want %v", got, test.want)
		}
	}
	for message, want := range map[string]string{
		"private message [bazel:private]":                                          "not_recorded",
		"old helper: Bazel completion check: Bazel client completion is uncertain": "client_completion",
		bazelrpc.ErrIdentity.Error() + " [bazel:private]":                          "identity_unspecified",
		"original failure: " + bazelrpc.ErrIdentity.Error():                        "identity_unspecified",
		"original failure: " + checkServerInfo.Error():                             "server_info_file",
		bazelrpc.ErrBusy.Error():                                                   "client_connected",
		bazelrpc.ErrReply.Error():                                                  "command_reply",
		bazelrpc.ErrReply.Error() + " [bazel:private]":                             "command_reply",
		bazelrpc.ErrReply.Error() + " [bazel:command_pid]":                         "command_pid",
	} {
		if got := bazelExitReason(message); got != want {
			t.Fatalf("exit check = %q, want %q", got, want)
		}
	}
}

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
		got, err := bazelServerDirectory(spec, pid, executable, cwd, argv)
		return err == nil && got == dir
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
	for _, test := range []struct {
		pid             int
		executable, cwd string
		argv            []string
		want            bazelMismatch
	}{
		{223, java, ws, args, checkPIDRecord},
		{222, java, builder, args, checkWorkspaceCwd},
		{222, "/other/java", ws, args, checkJavaPath},
		{222, java, ws, append(slices.Clone(args), "--private=do-not-print"), checkArgvRecord},
		{222, java, ws, args[:2], checkJarFlag},
		{222, java, ws, args[:len(args)-1], checkProduct},
	} {
		_, err := bazelServerDirectory(spec, test.pid, test.executable, test.cwd, test.argv)
		if !errors.Is(err, bazelrpc.ErrIdentity) || !errors.Is(err, test.want) ||
			bazelExitReason("idle verdict: "+err.Error()) != string(test.want) || strings.Contains(err.Error(), "do-not-print") {
			t.Errorf("expected diagnostic %s, got %v", string(test.want), err)
		}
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
		// In the original worker a normal exit without a server or any
		// remaining process needs no daemon exception (e.g. batch mode).
		// A status veto must not manufacture a permanent block there.
		c.onExit = true
		if err := verify(t.Context(), c); err != nil {
			t.Errorf("blocked normal batch exit %d without a survivor: %v", code, err)
		}
		c.spec.ClientExit.RequireIdleServer = true
		if verify(t.Context(), c) == nil {
			t.Errorf("cleared unverified cleanup on an empty scan after exit %d", code)
		}
		c.spec.ClientExit.RequireIdleServer = false
		c.onExit = false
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
