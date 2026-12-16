//go:build darwin

package process

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

func fastOptions() Options {
	opts := Options{
		GracePeriod:  300 * time.Millisecond,
		TermPeriod:   300 * time.Millisecond,
		KillPeriod:   2 * time.Second,
		DrainPeriod:  200 * time.Millisecond,
		PollPeriod:   10 * time.Millisecond,
		SamplePeriod: 20 * time.Millisecond,
	}
	// Our fixture is the instrumented test binary. Give it go test's
	// coverage directory so the runtime leaves its stderr untouched.
	if testing.CoverMode() != "" {
		opts.ExtraEnvNames = []string{"GOCOVERDIR"}
	}
	return opts
}

var jobCounter int

func newSpec(t *testing.T, argv []string) ports.ProcessSpec {
	t.Helper()
	jobCounter++
	return ports.ProcessSpec{
		Argv:      argv,
		Directory: t.TempDir(),
		Log: ports.LogLocation{
			StateDir: t.TempDir(),
			JobID:    "job-" + strconv.Itoa(os.Getpid()) + "-" + strings.ReplaceAll(t.Name()[4:], "/", "-") + "-" + strconv.Itoa(jobCounter),
		},
	}
}

func start(t *testing.T, s *Supervisor, spec ports.ProcessSpec) ports.ProcessHandle {
	t.Helper()
	res, err := s.Start(context.Background(), spec)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	h := res.Handle
	t.Cleanup(func() {
		h.RequestStop()
		select {
		case <-h.Done():
		case <-time.After(10 * time.Second):
			t.Error("handle did not finish during cleanup")
		}
	})
	return h
}

func wait(t *testing.T, h ports.ProcessHandle) model.ProcessResult {
	t.Helper()
	select {
	case <-h.Done():
	case <-time.After(15 * time.Second):
		t.Fatal("supervision did not finish")
	}
	res, err := h.Wait()
	if err != nil {
		t.Fatalf("wait: %v (result %+v)", err, res)
	}
	return res
}

func readLog(t *testing.T, s *Supervisor, spec ports.ProcessSpec) string {
	t.Helper()
	out, err := s.Tail(context.Background(), spec.Log, 10000)
	if err != nil {
		t.Fatalf("tail: %v", err)
	}
	return string(out)
}

// waitForLog polls the log until it matches pattern and returns the matches.
func waitForLog(t *testing.T, s *Supervisor, spec ports.ProcessSpec, pattern string, count int) [][]string {
	t.Helper()
	return waitForLogWithin(t, s, spec, pattern, count, 10*time.Second)
}

func waitForLogWithin(t *testing.T, s *Supervisor, spec ports.ProcessSpec, pattern string, count int, limit time.Duration) [][]string {
	t.Helper()
	re := regexp.MustCompile(pattern)
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		out, err := s.Tail(context.Background(), spec.Log, 10000)
		if err == nil {
			if m := re.FindAllStringSubmatch(string(out), -1); len(m) >= count {
				return m
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	out, _ := s.Tail(context.Background(), spec.Log, 40)
	t.Fatalf("log never matched %q %d times; tail:\n%s", pattern, count, out)
	return nil
}

func pids(t *testing.T, matches [][]string) []int {
	var out []int
	for _, m := range matches {
		pid, err := strconv.Atoi(m[1])
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, pid)
	}
	return out
}

func alive(pid int) bool {
	p, err := readProc(pid)
	return err == nil && !p.Zombie
}

func assertGone(t *testing.T, pids ...int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for _, pid := range pids {
		for alive(pid) {
			if time.Now().After(deadline) {
				t.Fatalf("process %d is still running", pid)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func TestOutputIsCapturedWithLastOutputTime(t *testing.T) {
	s := New(fastOptions())
	spec := newSpec(t, fixtureArgv("output"))
	h := start(t, s, spec)
	if id := h.Identity(); id.PID <= 0 || id.GroupID != id.PID || id.StartID == "" {
		t.Fatalf("unexpected identity %+v", id)
	}
	res := wait(t, h)
	if res.ExitCode == nil || *res.ExitCode != 0 || res.StopReason != "" ||
		res.Activity != model.ActivityStopped || res.ExitedAt == nil || res.Diagnostic != nil {
		t.Fatalf("unexpected result %+v", res)
	}
	if res.LastOutputAt == nil || res.LastOutputAt.Before(h.StartedAt()) || res.LastOutputAt.Location() != time.UTC {
		t.Fatalf("unexpected last output %v (started %v)", res.LastOutputAt, h.StartedAt())
	}
	log := readLog(t, s, spec)
	for _, want := range []string{"out-1\n", "out-3\n", "err-1\n"} {
		if !strings.Contains(log, want) {
			t.Fatalf("log missing %q:\n%s", want, log)
		}
	}
	tail, err := s.Tail(context.Background(), spec.Log, 2)
	if err != nil || strings.Count(string(tail), "\n") != 2 {
		t.Fatalf("tail 2: %q %v", tail, err)
	}
	path, _ := LogPath(spec.Log)
	assertMode(t, path, 0o600)
	assertMode(t, filepath.Dir(path), 0o700|os.ModeDir)
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode() != want {
		t.Fatalf("%s mode %v, want %v", path, info.Mode(), want)
	}
}

func TestNoOutputLeavesLastOutputUnset(t *testing.T) {
	s := New(fastOptions())
	spec := newSpec(t, fixtureArgv("silent"))
	res := wait(t, start(t, s, spec))
	if res.LastOutputAt != nil || res.ExitCode == nil || *res.ExitCode != 0 || res.Activity != model.ActivityStopped {
		t.Fatalf("unexpected result %+v", res)
	}
	if out, err := s.Tail(context.Background(), spec.Log, 5); err != nil || len(out) != 0 {
		t.Fatalf("expected an empty log: %q %v", out, err)
	}
}

func TestFailureKeepsExitCodeAndOutput(t *testing.T) {
	s := New(fastOptions())
	spec := newSpec(t, fixtureArgv("fail"))
	res := wait(t, start(t, s, spec))
	if res.ExitCode == nil || *res.ExitCode != 3 || res.StopReason != "" || res.Activity != model.ActivityStopped {
		t.Fatalf("unexpected result %+v", res)
	}
	if !strings.Contains(readLog(t, s, spec), "failing") {
		t.Fatal("partial output missing")
	}
}

func TestCancellationStopsDescendants(t *testing.T) {
	s := New(fastOptions())
	spec := newSpec(t, fixtureArgv("tree"))
	h := start(t, s, spec)
	descendants := pids(t, waitForLog(t, s, spec, `pid (\d+)`, 2))
	identity := h.Identity()
	if activity, err := s.Inspect(context.Background(), &identity, spec); err != nil || activity != model.ActivityLive {
		t.Fatalf("inspect while running: %v %v", activity, err)
	}
	h.RequestStop()
	h.RequestStop()
	select {
	case <-h.Stopping():
	case <-time.After(5 * time.Second):
		t.Fatal("stopping was not signalled")
	}
	res := wait(t, h)
	if res.StopReason != model.StopRequested || res.Activity != model.ActivityStopped || res.ExitedAt == nil {
		t.Fatalf("unexpected result %+v", res)
	}
	assertGone(t, append(descendants, identity.PID)...)
	if activity, err := s.Inspect(context.Background(), &identity, spec); err != nil || activity != model.ActivityStopped {
		t.Fatalf("inspect after stop: %v %v", activity, err)
	}
	if !strings.Contains(readLog(t, s, spec), "[xq] stopping: cancelled") {
		t.Fatal("stop note missing from the log")
	}
}

func TestRunTimeout(t *testing.T) {
	s := New(fastOptions())
	spec := newSpec(t, fixtureArgv("sleep"))
	spec.RunTimeout = 300 * time.Millisecond
	begin := time.Now()
	h := start(t, s, spec)
	res := wait(t, h)
	if res.StopReason != model.StopTimedOut || res.Activity != model.ActivityStopped || res.ExitCode != nil {
		t.Fatalf("unexpected result %+v", res)
	}
	if elapsed := time.Since(begin); elapsed < 300*time.Millisecond || elapsed > 5*time.Second {
		t.Fatalf("timeout took %v", elapsed)
	}
	h.RequestStop() // A later explicit stop does not replace the reason.
	if res, _ := h.Wait(); res.StopReason != model.StopTimedOut {
		t.Fatalf("stop reason changed: %+v", res)
	}
	select {
	case <-h.Stopping():
	default:
		t.Fatal("stopping channel not closed")
	}
}

func TestEscalationToSIGKILL(t *testing.T) {
	s := New(fastOptions())
	spec := newSpec(t, fixtureArgv("stubborn"))
	h := start(t, s, spec)
	waitForLog(t, s, spec, `ready`, 1)
	h.RequestStop()
	res := wait(t, h)
	if res.StopReason != model.StopRequested || res.Activity != model.ActivityStopped || res.ExitCode != nil ||
		res.Diagnostic == nil || res.Diagnostic.Code != DiagTerminatedSignal {
		t.Fatalf("unexpected result %+v", res)
	}
	log := readLog(t, s, spec)
	for _, want := range []string{"sending interrupt", "sending terminated", "sending killed"} {
		if !strings.Contains(log, want) {
			t.Fatalf("log missing %q:\n%s", want, log)
		}
	}
}

func TestGracefulStopPreservesSuccessfulExit(t *testing.T) {
	opts := fastOptions()
	opts.GracePeriod = 5 * time.Second // Race-enabled children pause at exit.
	s := New(opts)
	spec := newSpec(t, fixtureArgv("graceful"))
	h := start(t, s, spec)
	waitForLog(t, s, spec, `ready`, 1)
	h.RequestStop()
	res := wait(t, h)
	if res.StopReason != model.StopRequested || res.ExitCode == nil || *res.ExitCode != 0 ||
		res.Activity != model.ActivityStopped {
		t.Fatalf("unexpected result %+v", res)
	}
	if !strings.Contains(readLog(t, s, spec), "interrupted") {
		t.Fatal("output after SIGINT missing")
	}
}

func TestStopAfterNaturalExitIsIgnored(t *testing.T) {
	s := New(fastOptions())
	spec := newSpec(t, fixtureArgv("output"))
	h := start(t, s, spec)
	res := wait(t, h)
	h.RequestStop()
	if res.StopReason != "" {
		t.Fatalf("unexpected stop reason %+v", res)
	}
	select {
	case <-h.Stopping():
		t.Fatal("natural exit must not signal stopping")
	default:
	}
}

func TestSignalGroupsAfterExit(t *testing.T) {
	members := []procInfo{{PGID: 22}, {PGID: 22}, {PGID: 33}}
	if got := signalGroups(11, members, true); !slices.Equal(got, []int{22, 33}) {
		t.Fatalf("included a group with no live members: %v", got)
	}
	if got := signalGroups(11, append(members, procInfo{PGID: 11}), true); !slices.Equal(got, []int{22, 33, 11}) {
		t.Fatalf("lost survivors in the leader's group: %v", got)
	}
	if got := signalGroups(11, members, false); !slices.Equal(got, []int{11, 22, 33}) {
		t.Fatalf("explicit stop dropped original group: %v", got)
	}
	if got := signalGroups(11, nil, false); !slices.Equal(got, []int{11}) {
		t.Fatalf("lost the original group on failed scan: %v", got)
	}
}

func TestLeftoverGroupMembersAreStopped(t *testing.T) {
	s := New(fastOptions())
	spec := newSpec(t, fixtureArgv("leftover"))
	h := start(t, s, spec)
	res := wait(t, h)
	if res.ExitCode == nil || *res.ExitCode != 0 || res.StopReason != "" || res.Activity != model.ActivityStopped {
		t.Fatalf("unexpected result %+v", res)
	}
	assertGone(t, pids(t, waitForLog(t, s, spec, `pid (\d+)`, 1))...)
	if !strings.Contains(readLog(t, s, spec), "left after exit") {
		t.Fatal("leftover note missing")
	}
}

func TestShortLivedGroupHelperCanFinishNormally(t *testing.T) {
	opts := fastOptions()
	opts.DaemonTools = []string{"sh"}
	s := New(opts)
	spec := newSpec(t, []string{"/bin/sh", "-c", `(sleep 0.08 && echo drained > finished) & exit 0`})
	res := wait(t, start(t, s, spec))
	log := readLog(t, s, spec)
	if res.ExitCode == nil || *res.ExitCode != 0 || res.Activity != model.ActivityStopped ||
		res.Diagnostic != nil || strings.Contains(log, "sending interrupt") {
		t.Fatalf("short-lived helper was interrupted: %+v\n%s", res, log)
	}
	if data, err := os.ReadFile(filepath.Join(spec.Directory, "finished")); err != nil || string(data) != "drained\n" {
		t.Fatalf("helper did not finish: %q, %v", data, err)
	}
}

func TestEscapedDaemonIsUnverified(t *testing.T) {
	s := New(fastOptions())
	spec := newSpec(t, fixtureArgv("daemon"))
	h := start(t, s, spec)
	res := wait(t, h)
	daemon := pids(t, waitForLog(t, s, spec, `pid (\d+)`, 1))[0]
	t.Cleanup(func() { syscall.Kill(daemon, syscall.SIGKILL) })
	if res.ExitCode == nil || *res.ExitCode != 0 || res.Activity != model.ActivityUnverified ||
		res.Diagnostic == nil || res.Diagnostic.Code != DiagEscapedProcesses {
		t.Fatalf("unexpected result %+v", res)
	}
	identity := h.Identity()
	for _, id := range []*model.ProcessIdentity{&identity, nil} {
		if activity, err := s.Inspect(context.Background(), id, spec); err != nil || activity != model.ActivityLive {
			t.Fatalf("inspect with escaped daemon (identity %v): %v %v", id, activity, err)
		}
	}
	syscall.Kill(daemon, syscall.SIGKILL)
	assertGone(t, daemon)
	for _, id := range []*model.ProcessIdentity{&identity, nil} {
		if activity, err := s.Inspect(context.Background(), id, spec); err != nil || activity != model.ActivityStopped {
			t.Fatalf("inspect after daemon exit (identity %v): %v %v", id, activity, err)
		}
	}
}

// fakeCheck verifies one daemon tool.
type fakeCheck struct {
	tool     string
	activity model.ProcessActivity
	calls    int
}

func (f *fakeCheck) Applies(tool string, _ ports.ProcessSpec) bool { return tool == f.tool }
func (f *fakeCheck) Check(context.Context, ports.ProcessSpec) (model.ProcessActivity, error) {
	f.calls++
	return f.activity, nil
}

func TestInterruptedDaemonToolNeedsToolCheck(t *testing.T) {
	exe := filepath.Base(fixtureArgv("sleep")[0])
	for _, tt := range []struct {
		name   string
		checks []ToolCheck
		want   model.ProcessActivity
	}{
		{"no check", nil, model.ActivityUnverified},
		{"check clears", []ToolCheck{&fakeCheck{tool: exe, activity: model.ActivityStopped}}, model.ActivityStopped},
		{"check live", []ToolCheck{&fakeCheck{tool: exe, activity: model.ActivityLive}}, model.ActivityUnverified},
		{"irrelevant check", []ToolCheck{&fakeCheck{tool: "other", activity: model.ActivityStopped}}, model.ActivityUnverified},
		{"one relevant check live", []ToolCheck{
			&fakeCheck{tool: exe, activity: model.ActivityStopped},
			&fakeCheck{tool: exe, activity: model.ActivityLive},
		}, model.ActivityUnverified},
	} {
		t.Run(tt.name, func(t *testing.T) {
			opts := fastOptions()
			opts.DaemonTools = []string{exe}
			opts.ToolChecks = tt.checks
			s := New(opts)
			spec := newSpec(t, fixtureArgv("sleep"))
			h := start(t, s, spec)
			waitForLog(t, s, spec, `ready`, 1)
			h.RequestStop()
			res := wait(t, h)
			if res.Activity != tt.want {
				t.Fatalf("unexpected result %+v", res)
			}
			if tt.want != model.ActivityStopped && (res.Diagnostic == nil || res.Diagnostic.Code != DiagToolUnverified) {
				t.Fatalf("expected a tool diagnostic: %+v", res)
			}
			identity := h.Identity()
			activity, err := s.Inspect(context.Background(), &identity, spec)
			switch tt.name {
			case "no check", "irrelevant check":
				if activity != model.ActivityUnverified || !errors.Is(err, ErrToolActivityUnverified) {
					t.Fatalf("inspect without a relevant check: %v %v", activity, err)
				}
			case "check clears":
				if activity != model.ActivityStopped || err != nil {
					t.Fatalf("inspect with a clearing check: %v %v", activity, err)
				}
			default:
				if activity != model.ActivityLive {
					t.Fatalf("inspect with a live check: %v %v", activity, err)
				}
			}
		})
	}
}

func TestNaturalExitOfDaemonToolIsStopped(t *testing.T) {
	opts := fastOptions()
	opts.DaemonTools = []string{filepath.Base(fixtureArgv("output")[0])}
	s := New(opts)
	res := wait(t, start(t, s, newSpec(t, fixtureArgv("output"))))
	if res.Activity != model.ActivityStopped {
		t.Fatalf("unexpected result %+v", res)
	}
}

func TestDaemonToolDetectedBelowWrapper(t *testing.T) {
	opts := fastOptions()
	opts.DaemonTools = []string{filepath.Base(fixtureArgv("sleep")[0])}
	s := New(opts)
	argv := fixtureArgv("sleep")
	// The shell keeps running as the leader, so the tool is a descendant.
	spec := newSpec(t, []string{"/bin/sh", "-c", `"$0" "$@"; :`, argv[0], argv[1], argv[2]})
	h := start(t, s, spec)
	waitForLog(t, s, spec, `ready`, 1)
	time.Sleep(100 * time.Millisecond) // Allow a sample.
	h.RequestStop()
	if res := wait(t, h); res.Activity != model.ActivityUnverified ||
		res.Diagnostic == nil || res.Diagnostic.Code != DiagToolUnverified {
		t.Fatalf("unexpected result %+v", res)
	}

	// Every marked group member has exited, yet an unmarked daemon server
	// started before the job could still be building for it. A fresh
	// supervisor must not lose the detected involvement, even after the log
	// rotated away the detection note.
	identity := h.Identity()
	assertGone(t, identity.PID)
	path, _ := LogPath(spec.Log)
	if err := os.Rename(path, path+".1"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("rotated\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	inspect := func(checks []ToolCheck, id *model.ProcessIdentity) (model.ProcessActivity, error) {
		fresh := opts
		fresh.ToolChecks = checks
		return New(fresh).Inspect(context.Background(), id, spec)
	}
	tool := opts.DaemonTools[0]
	for _, id := range []*model.ProcessIdentity{&identity, nil} {
		for _, checks := range [][]ToolCheck{
			nil,
			{&fakeCheck{tool: "other", activity: model.ActivityStopped}},
		} {
			if activity, err := inspect(checks, id); activity != model.ActivityUnverified || !errors.Is(err, ErrToolActivityUnverified) {
				t.Fatalf("fresh inspect (identity %v, %d checks): %v %v", id, len(checks), activity, err)
			}
		}
		if activity, err := inspect([]ToolCheck{&fakeCheck{tool: tool, activity: model.ActivityLive}}, id); activity != model.ActivityLive {
			t.Fatalf("fresh inspect with a live tool check: %v %v", activity, err)
		}
		if activity, err := inspect([]ToolCheck{&fakeCheck{tool: tool, activity: model.ActivityStopped}}, id); activity != model.ActivityStopped || err != nil {
			t.Fatalf("fresh inspect with a clearing tool check: %v %v", activity, err)
		}
	}
	// Evidence without a launch log is inconsistent, not proof of no launch.
	os.Remove(path)
	os.Remove(path + ".1")
	if activity, err := inspect(nil, nil); activity != model.ActivityUnverified || err == nil {
		t.Fatalf("inspect with evidence but no log: %v %v", activity, err)
	}
}

func TestToolCheckCannotClearMarkedProcess(t *testing.T) {
	opts := fastOptions()
	opts.DaemonTools = []string{filepath.Base(fixtureArgv("daemon")[0])}
	opts.ToolChecks = []ToolCheck{&fakeCheck{tool: opts.DaemonTools[0], activity: model.ActivityStopped}}
	s := New(opts)
	// The leader is killed, so the daemon tool counts as interrupted and the
	// check runs, but its child in a new session still carries the marker.
	spec := newSpec(t, fixtureArgv("daemon-wait"))
	h := start(t, s, spec)
	daemon := pids(t, waitForLog(t, s, spec, `pid (\d+)`, 1))[0]
	t.Cleanup(func() { syscall.Kill(daemon, syscall.SIGKILL) })
	h.RequestStop()
	res, _ := h.Wait()
	if res.Activity != model.ActivityUnverified || res.Diagnostic == nil || res.Diagnostic.Code != DiagEscapedProcesses {
		t.Fatalf("unexpected result %+v", res)
	}
	if opts.ToolChecks[0].(*fakeCheck).calls == 0 {
		t.Fatal("tool check was not consulted")
	}
	identity := h.Identity()
	for _, id := range []*model.ProcessIdentity{&identity, nil} {
		if activity, err := s.Inspect(context.Background(), id, spec); err != nil || activity != model.ActivityLive {
			t.Fatalf("inspect with marked process (identity %v): %v %v", id, activity, err)
		}
	}
	syscall.Kill(daemon, syscall.SIGKILL)
	assertGone(t, daemon)
	if activity, err := s.Inspect(context.Background(), &identity, spec); err != nil || activity != model.ActivityStopped {
		t.Fatalf("inspect after daemon exit: %v %v", activity, err)
	}
}

func TestDaemonEvidence(t *testing.T) {
	loc := ports.LogLocation{StateDir: t.TempDir(), JobID: "job-1"}
	if tools, err := readEvidence(loc); err != nil || tools != nil {
		t.Fatalf("missing evidence: %v %v", tools, err)
	}
	if err := os.MkdirAll(filepath.Join(loc.StateDir, "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, set := range [][]string{{"bazel"}, {"bazel", "bazelisk"}} {
		if err := writeEvidence(loc, set); err != nil {
			t.Fatal(err)
		}
		tools, err := readEvidence(loc)
		if err != nil || strings.Join(tools, ",") != strings.Join(set, ",") {
			t.Fatalf("read evidence: %v %v", tools, err)
		}
	}
	path, _ := evidencePath(loc)
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("evidence permissions: %v %v", info, err)
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
		t.Fatalf("temporary evidence files left behind: %v", entries)
	}
	os.WriteFile(path, nil, 0o600)
	if _, err := readEvidence(loc); err == nil {
		t.Fatal("empty evidence must not read as no evidence")
	}
}

func TestInterruptedLaunchInspection(t *testing.T) {
	// The Go fixture exposes its exec environment, so the job marker proves it
	// live. /bin/sleep is an Apple platform binary whose environment the kernel
	// redacts, so marker absence proves nothing and OS evidence must keep it
	// from being reported stopped.
	for _, tc := range []struct {
		name string
		argv []string
		want model.ProcessActivity
	}{
		{"marked", fixtureArgv("sleep"), model.ActivityLive},
		{"apple_binary", []string{"/bin/sleep", "5"}, model.ActivityUnverified},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New(fastOptions())
			spec := newSpec(t, tc.argv)
			// No log: Start never reached launch.
			if activity, err := s.Inspect(context.Background(), nil, spec); err != nil || activity != model.ActivityStopped {
				t.Fatalf("inspect without log: %v %v", activity, err)
			}
			// Simulate a child launched by a worker that died before saving identity.
			path, _ := LogPath(spec.Log)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(spec.Argv[0], spec.Argv[1:]...)
			cmd.Dir = spec.Directory
			cmd.Env = []string{JobEnvVar + "=" + spec.Log.JobID}
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
			time.Sleep(100 * time.Millisecond) // Let exec complete.
			if activity, _ := s.Inspect(context.Background(), nil, spec); activity != tc.want {
				t.Fatalf("inspect with orphan: %v, want %v", activity, tc.want)
			}
			cmd.Process.Kill()
			cmd.Wait()
			if activity, err := s.Inspect(context.Background(), nil, spec); err != nil || activity != model.ActivityStopped {
				t.Fatalf("inspect after orphan exit: %v %v", activity, err)
			}
		})
	}
}

func TestInspectRecordsDaemonInOrphanedWrapper(t *testing.T) {
	for _, savedIdentity := range []bool{false, true} {
		t.Run("saved_identity="+strconv.FormatBool(savedIdentity), func(t *testing.T) {
			ctx := t.Context()
			argv := fixtureArgv("sleep")
			opts := fastOptions()
			opts.DaemonTools = []string{filepath.Base(argv[0])}
			s := New(opts)
			spec := newSpec(t, append([]string{"/bin/sh", "-c", `"$0" "$@"; :`}, argv...))

			// Simulate a worker lost before it can sample the wrapped tool.
			path, err := LogPath(spec.Log)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			log, err := os.Create(path)
			if err != nil {
				t.Fatal(err)
			}
			defer log.Close()
			cmd := exec.Command(spec.Argv[0], spec.Argv[1:]...)
			cmd.Env = []string{JobEnvVar + "=" + spec.Log.JobID}
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			cmd.Stdout, cmd.Stderr = log, log
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			pid := cmd.Process.Pid
			t.Cleanup(func() {
				if cmd.ProcessState == nil {
					_ = syscall.Kill(-pid, syscall.SIGKILL)
					_ = cmd.Wait()
				}
			})
			waitForLog(t, s, spec, `ready`, 1)
			var identity *model.ProcessIdentity
			if savedIdentity {
				found, err := s.LookupIdentity(ctx, pid)
				if err != nil {
					t.Fatal(err)
				}
				identity = &found
			}
			if activity, err := s.Inspect(ctx, identity, spec); err != nil || activity != model.ActivityLive {
				t.Fatalf("inspect with orphan: %v %v", activity, err)
			}
			members, err := listGroup(pid)
			if err != nil {
				t.Fatal(err)
			}
			if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			_ = cmd.Wait()
			for _, member := range members {
				assertGone(t, member.PID)
			}
			if activity, err := New(opts).Inspect(ctx, identity, spec); activity != model.ActivityUnverified || !errors.Is(err, ErrToolActivityUnverified) {
				t.Fatalf("fresh inspect after orphan exit: %v %v", activity, err)
			}
		})
	}
}

func TestInspectRejectsReusedPID(t *testing.T) {
	s := New(fastOptions())
	spec := newSpec(t, fixtureArgv("output"))
	self, err := s.LookupIdentity(context.Background(), os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	// Same PID and group, different start: the identified process is gone and
	// the live test process must not be reported as its group.
	other := self
	start, _ := parseStartID(self.StartID)
	start.Sec--
	other.StartID = start.String()
	if err := os.MkdirAll(filepath.Join(spec.Log.StateDir, "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if activity, err := s.Inspect(context.Background(), &other, spec); err != nil || activity != model.ActivityStopped {
		t.Fatalf("inspect with stale start ID: %v %v", activity, err)
	}
}

func TestLookupIdentity(t *testing.T) {
	s := New(Options{})
	id, err := s.LookupIdentity(context.Background(), os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	again, _ := s.LookupIdentity(context.Background(), os.Getpid())
	if id.PID != os.Getpid() || id.GroupID != syscall.Getpgrp() || id.StartID == "" || again != id {
		t.Fatalf("unexpected identity %+v / %+v", id, again)
	}
	cmd := exec.Command("/usr/bin/true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LookupIdentity(context.Background(), cmd.Process.Pid); !errors.Is(err, ports.ErrProcessMissing) {
		t.Fatalf("expected a missing process, got %v", err)
	}
}

func TestEnvironmentAndDirectArgv(t *testing.T) {
	opts := fastOptions()
	opts.Environ = []string{
		"PATH=/usr/bin:/bin", "HOME=/tmp/home", "SECRET_TOKEN=hunter2",
		"LC_ALL=C", "DEVELOPER_DIR=/Applications/X.app", "XQ_JOB_ID=spoofed", "CUSTOM=1", "XQ_BAZEL_OUTPUT_BASE=spoofed",
		"IBToolNeverDeque=spoofed", "SWIFTBUILD_LAUNCH_IN_PROCESS=spoofed", "XCBUILD_LAUNCH_IN_PROCESS=spoofed",
	}
	opts.ExtraEnvNames = []string{"CUSTOM", "XQ_BAZEL_OUTPUT_BASE", "IBToolNeverDeque", "SWIFTBUILD_LAUNCH_IN_PROCESS", "XCBUILD_LAUNCH_IN_PROCESS"}
	s := New(opts)
	spec := newSpec(t, fixtureArgv("env"))
	spec.BazelOutputBase = filepath.Join(spec.Log.StateDir, "bazel", "slot-1")
	wait(t, start(t, s, spec))
	log := readLog(t, s, spec)
	dir, _ := filepath.EvalSymlinks(spec.Directory)
	for _, want := range []string{
		"cwd=" + dir, "env:PATH=/usr/bin:/bin", "env:LC_ALL=C", "env:CUSTOM=1",
		"env:DEVELOPER_DIR=/Applications/X.app", "env:NSUnbufferedIO=YES", "env:IBToolNeverDeque=1\n",
		"env:SWIFTBUILD_LAUNCH_IN_PROCESS=YES\n", "env:XCBUILD_LAUNCH_IN_PROCESS=YES\n",
		"env:XQ_BAZEL_OUTPUT_BASE=" + spec.BazelOutputBase + "\n",
		"env:" + JobEnvVar + "=" + spec.Log.JobID + "\n",
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("log missing %q:\n%s", want, log)
		}
	}
	if strings.Contains(log, "SECRET_TOKEN") || strings.Contains(log, "spoofed") {
		t.Fatalf("unexpected variable passed:\n%s", log)
	}

	// A relative executable resolves in the directory and argv is not
	// interpreted by a shell.
	script := filepath.Join(spec.Directory, "args.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nfor a in \"$@\"; do echo \"[$a]\"; done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	spec2 := newSpec(t, []string{"./args.sh", "two words", "$HOME", "a;b"})
	spec2.Directory = spec.Directory
	wait(t, start(t, s, spec2))
	if got := readLog(t, s, spec2); got != "[two words]\n[$HOME]\n[a;b]\n" {
		t.Fatalf("unexpected argv output %q", got)
	}
}

func TestXcodeFileListDiagnostic(t *testing.T) {
	const message = "error: Unable to load contents of file list: '/private/build data/copy.xcfilelist' (in target 'App')"
	for _, tc := range []struct {
		name, output, exit string
		want               bool
	}{
		{"missing list", message, "65", true},
		{"unreadable list", "error: Unable to read contents of XCFileList '/private/data.xcfilelist'", "65", true},
		{"successful output", message, "0", false},
		{"another tool", message, "1", false},
		{"other Xcode error", "error: build failed\nwarning: file.xcfilelist", "65", false},
		{"only a warning", strings.Replace(message, "error:", "warning:", 1), "65", false},
		{"echoed input", "echo " + message, "65", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New(fastOptions())
			spec := newSpec(t, []string{"/bin/sh", "-c", `printf '%s\n' "$1" >&2; exit "$2"`, "probe", tc.output, tc.exit})
			result := wait(t, start(t, s, spec))
			if result.Activity != model.ActivityStopped || result.ExitCode == nil ||
				strconv.Itoa(*result.ExitCode) != tc.exit || (result.Diagnostic != nil) != tc.want {
				t.Fatalf("unexpected result %+v", result)
			}
			if d := result.Diagnostic; d != nil && (d.Code != "xcode_file_list_unreadable" ||
				!strings.Contains(d.Hint, "same job") || strings.Contains(d.Message+d.Hint, "/private/")) {
				t.Fatalf("expected a static hint without project data, got %+v", d)
			}
		})
	}
}

func TestFailedHelperRecheckRequiresNoDaemonEvidence(t *testing.T) {
	s := New(fastOptions())
	spec := newSpec(t, []string{"/bin/sh", "-c", "exit 1"})
	h := start(t, s, spec)
	result := wait(t, h)
	id := h.Identity()
	spec.ClientExit = &ports.ClientExit{At: *result.ExitedAt, Code: 1, Recheck: &ports.ToolRecheck{}}
	if activity, err := s.Inspect(t.Context(), &id, spec); err != nil || activity != model.ActivityStopped {
		t.Fatalf("ordinary failure with no surviving processes: %s, %v", activity, err)
	}
	if err := writeEvidence(spec.Log, []string{"bazel"}); err != nil {
		t.Fatal(err)
	}
	// No JVM is running. The general recovery check for a completed
	// Bazel client may allow this, but a failed helper recheck cannot.
	if activity, err := s.Inspect(t.Context(), &id, spec); !errors.Is(err, ErrToolActivityUnverified) || activity != model.ActivityUnverified {
		t.Fatalf("daemon evidence was lost: %s, %v", activity, err)
	}
}

func TestLaunchFailure(t *testing.T) {
	s := New(fastOptions())
	spec := newSpec(t, []string{"/nonexistent/xq-tool"})
	res, err := s.Start(context.Background(), spec)
	if err == nil || res.Handle != nil || res.Activity != model.ActivityStopped {
		t.Fatalf("expected a verified launch failure: %+v %v", res, err)
	}
	if !strings.Contains(readLog(t, s, spec), "[xq] launch failed") {
		t.Fatal("launch failure not logged")
	}
	// The log from the failed attempt is evidence and is never replaced.
	res, err = s.Start(context.Background(), spec)
	if err == nil || res.Handle != nil || res.Activity != model.ActivityStopped {
		t.Fatalf("expected refusal to reuse a log: %+v %v", res, err)
	}
	for _, bad := range []ports.ProcessSpec{
		{Argv: nil, Directory: spec.Directory, Log: spec.Log},
		{Argv: []string{"/usr/bin/true"}, Directory: "relative", Log: spec.Log},
		{Argv: []string{"/usr/bin/true"}, Directory: spec.Directory, Log: ports.LogLocation{StateDir: spec.Log.StateDir, JobID: "../x"}},
	} {
		if res, err := s.Start(context.Background(), bad); err == nil || res.Handle != nil || res.Activity != model.ActivityStopped {
			t.Fatalf("expected validation failure for %+v", bad)
		}
	}
}

func TestLogIsBoundedAndKeepsTail(t *testing.T) {
	opts := fastOptions()
	opts.LogLimit = 64 << 10
	opts.TailLimit = 4 << 10
	s := New(opts)
	const lines = 20000 // About 1 MiB.
	spec := newSpec(t, fixtureArgv("flood", strconv.Itoa(lines)))
	res := wait(t, start(t, s, spec))
	if res.ExitCode == nil || *res.ExitCode != 0 {
		t.Fatalf("unexpected result %+v", res)
	}
	path, _ := LogPath(spec.Log)
	var total int64
	for _, p := range []string{path, path + ".1"} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		total += info.Size()
	}
	if total > opts.LogLimit || total < opts.LogLimit/2 {
		t.Fatalf("log size %d outside bound %d", total, opts.LogLimit)
	}
	tail, err := s.Tail(context.Background(), spec.Log, 3)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Split(strings.TrimSuffix(string(tail), "\n"), "\n")
	if len(got) != 3 || !strings.HasPrefix(got[2], "line 0020000 ") || !strings.HasPrefix(got[0], "line 0019998 ") {
		t.Fatalf("unexpected tail %q", tail)
	}
	all, err := s.Tail(context.Background(), spec.Log, 1_000_000)
	if err != nil || len(all) > opts.TailLimit || !bytes.HasPrefix(all, []byte("line ")) {
		t.Fatalf("tail is not bounded to whole lines: %d bytes, %v", len(all), err)
	}
}

func TestTailErrors(t *testing.T) {
	loc := ports.LogLocation{StateDir: t.TempDir(), JobID: "missing"}
	if _, err := (Logs{}).Tail(context.Background(), loc, 10); !errors.Is(err, ports.ErrLogUnavailable) {
		t.Fatalf("expected unavailable log, got %v", err)
	}
	if _, err := (Logs{}).Tail(context.Background(), loc, 0); err == nil {
		t.Fatal("expected lines < 1 to be rejected")
	}
}

func TestLastLines(t *testing.T) {
	for _, tt := range []struct {
		in        string
		n         int
		truncated bool
		want      string
	}{
		{"a\nb\nc\n", 2, false, "b\nc\n"},
		{"a\nb\nc", 2, false, "b\nc"},
		{"a\nb\n", 5, false, "a\nb\n"},
		{"tial\nb\nc\n", 5, true, "b\nc\n"},
		{"partial", 1, true, "partial"},
		{"", 1, false, ""},
	} {
		if got := string(lastLines([]byte(tt.in), tt.n, tt.truncated)); got != tt.want {
			t.Errorf("lastLines(%q, %d, %v) = %q, want %q", tt.in, tt.n, tt.truncated, got, tt.want)
		}
	}
}
