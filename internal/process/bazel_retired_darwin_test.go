//go:build darwin

package process

import (
	"crypto/md5"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// A separate process is necessary because POSIX record locks are process-wide.
func TestRetiredBazelLock(t *testing.T) {
	if want := os.Getenv("XQ_TEST_CLIENT_LOCK"); want != "" {
		lock := syscall.Flock_t{Type: syscall.F_WRLCK, Len: 1}
		if err := syscall.FcntlFlock(3, syscall.F_GETLK, &lock); err != nil {
			t.Fatal(err)
		}
		switch want {
		case "held":
			if lock.Type != syscall.F_RDLCK || int(lock.Pid) != os.Getppid() {
				t.Fatalf("no shared startup lock from parent: %+v", lock)
			}
		case "free":
			if lock.Type != syscall.F_UNLCK {
				t.Fatalf("startup still blocked: %+v", lock)
			}
		}
		return
	}
	c, base, since := retiredFixture(t)
	c.spec.BazelOutputBase = ""
	c.spec.ClientExit.Recheck.SearchRoot = filepath.Dir(base)
	observer, err := os.OpenFile(filepath.Join(base, "lock"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()
	probe := func(want string) {
		t.Helper()
		cmd := exec.Command(os.Args[0], "-test.run=^TestRetiredBazelLock$")
		cmd.Env = append(os.Environ(), "XQ_TEST_CLIENT_LOCK="+want, "GORACE=atexit_sleep_ms=0")
		cmd.ExtraFiles = []*os.File{observer}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("probe %s: %v\n%s", want, err, out)
		}
	}
	guard := c.spec.ClientExit.Recheck
	err = checkRetiredBazel(t.Context(), c, since, func() error {
		probe("held")
		return nil
	})
	if err != nil || guard.StartupLock == nil {
		t.Fatalf("expected a guard through restoration: %v", err)
	}
	probe("held")
	if err := guard.StartupLock.Close(); err != nil {
		t.Fatal(err)
	}
	probe("free")
	guard.StartupLock = nil
	if err := checkRetiredBazel(t.Context(), c, since, func() error {
		return errors.New("client appeared")
	}); err == nil || guard.StartupLock != nil {
		t.Fatal("a failed rescan transferred a guard")
	}
	probe("free")
}

func retiredFixture(t *testing.T) (clientCompletion, string, startTime) {
	t.Helper()
	return retiredFixtureAt(t, t.TempDir())
}

func retiredFixtureAt(t *testing.T, base string) (clientCompletion, string, startTime) {
	t.Helper()
	spec := newSpec(t, []string{"steve", "test"})
	builder, err := filepath.EvalSymlinks(spec.Directory)
	if err != nil {
		t.Fatal(err)
	}
	spec.BuilderRoot = builder
	spec.Directory = filepath.Join(builder, "app")
	install := t.TempDir()
	spec.BazelOutputBase = base
	jar := filepath.Join(install, "A-server.jar")
	java := filepath.Join(install, "embedded_tools/jdk/bin/java")
	server := filepath.Join(base, "server")
	for _, dir := range []string{spec.Directory, server, filepath.Dir(java), filepath.Join(spec.Log.StateDir, "logs")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(install, filepath.Join(base, "install")); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/usr/bin/true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.ProcessState.Pid()
	when := time.Now().Add(-time.Minute)
	since := startTimeOf(when.Add(-time.Minute))
	id := model.ProcessIdentity{PID: pid, GroupID: pid, StartID: since.String()}
	rec, err := createLaunchRecord(spec.Log)
	if err != nil {
		t.Fatal(err)
	}
	if err := rec.commit(id); err != nil {
		t.Fatal(err)
	}
	if err := writeEvidence(spec.Log, []string{"bazel"}); err != nil {
		t.Fatal(err)
	}
	args := []string{"bazel(" + filepath.Base(builder) + ")", "-jar", jar, "--output_base=" + base,
		"--workspace_directory=" + builder, "--install_base=" + install, "--product_name=Bazel"}
	for path, data := range map[string]string{
		jar: "", java: "", filepath.Join(base, "DO_NOT_BUILD_HERE"): builder,
		filepath.Join(server, "cmdline"): strings.Join(args, "\x00"),
		filepath.Join(base, "lock"):      fmt.Sprintf("pid=%d\nowner=client\ncwd=%s\n", pid, spec.Directory),
	} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, when, when); err != nil {
			t.Fatal(err)
		}
	}
	spec.ClientExit = &ports.ClientExit{At: when.Add(30 * time.Second), RequireIdleServer: true, Recheck: &ports.ToolRecheck{}}
	return clientCompletion{spec: spec, leader: &id, tools: []string{"steve", "bazel"}}, base, since
}

func TestPassiveRetiredServerObservation(t *testing.T) {
	c, base, since := retiredFixture(t)
	c.spec.ClientExit.Recheck = nil
	if got := observeBazelBase(t.Context(), c.spec, since, ports.BazelLocation{}, &ports.BazelReport{}); got != "retired_records_match" {
		t.Fatal(got)
	}
	if got := observeBazelBase(t.Context(), c.spec, since, ports.BazelLocation{OutputBase: filepath.Join(base, "private-missing-path")}, &ports.BazelReport{}); got != "hint_unavailable" {
		t.Fatal(got)
	}
}

func TestFailedCommandRequiresOriginalBazelEvidence(t *testing.T) {
	for _, mode := range []string{"original", "no-client", "wrapper", "missing-launch", "missing-server", "general-recovery", "other-executable", "name-only", "interrupted", "shell-signal"} {
		t.Run(mode, func(t *testing.T) {
			c, base, _ := retiredFixture(t)
			spec := c.spec
			spec.Argv = []string{"xcodebuild", "test"}
			spec.ClientExit.Code = 65
			guard := spec.ClientExit.Recheck
			log, err := LogPath(spec.Log)
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "no-client":
				err = os.Remove(strings.TrimSuffix(log, ".log") + evidenceSuffix)
			case "wrapper":
				err = writeEvidence(spec.Log, []string{"steve"})
			case "missing-launch":
				err = os.Remove(strings.TrimSuffix(log, ".log") + launchSuffix)
			case "missing-server":
				err = os.Remove(filepath.Join(base, "server", "cmdline"))
			case "general-recovery":
				spec.ClientExit.Recheck = nil
			case "other-executable":
				spec.Argv = []string{"other"}
				spec.ClientExit.Code = 42
			case "name-only":
				spec.Argv = []string{"bazel"}
				err = os.Remove(strings.TrimSuffix(log, ".log") + evidenceSuffix)
			case "interrupted":
				spec.ClientExit.Code = 8
			case "shell-signal":
				spec.Argv = []string{"sh", "-c", "exit 130"}
				spec.ClientExit.Code = 130
			}
			if err != nil {
				t.Fatal(err)
			}
			activity, err := New(Options{}).Inspect(t.Context(), c.leader, spec)
			if guard.StartupLock != nil {
				defer guard.StartupLock.Close()
			}
			if mode == "original" || mode == "other-executable" {
				if err != nil || activity != model.ActivityStopped || guard.StartupLock == nil {
					t.Fatalf("matching retired server did not transfer its lock: %s %v", activity, err)
				}
			} else if err == nil || activity != model.ActivityUnverified || guard.StartupLock != nil {
				t.Fatalf("insufficient evidence cleared the block: %s %v", activity, err)
			}
		})
	}
}

func TestRetiredBazelRequiresMatchingEvidence(t *testing.T) {
	for _, test := range []string{"old-lock", "later-client", "other-workspace", "missing-tool", "wrong-launch", "missing-cmdline",
		"stale-server", "replaced-lock", "bad-hint", "live-record", "ordinary-recovery", "interrupted", "auto", "ambiguous",
		"sibling-project", "live-client", "retargeted-client"} {
		t.Run(test, func(t *testing.T) {
			c, base, since := retiredFixture(t)
			guard := c.spec.ClientExit.Recheck
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			lock := filepath.Join(base, "lock")
			server := filepath.Join(base, "server")
			old := time.Now().Add(-time.Hour)
			rescan := func() error { return nil }
			switch test {
			case "old-lock":
				check(os.Chtimes(lock, old, old))
			case "later-client":
				check(os.Chtimes(lock, time.Now(), time.Now()))
			case "other-workspace":
				check(os.WriteFile(filepath.Join(base, "DO_NOT_BUILD_HERE"), []byte(t.TempDir()), 0600))
			case "sibling-project":
				c.spec.BuilderRoot = filepath.Dir(c.spec.BuilderRoot)
				c.spec.Directory = filepath.Join(c.spec.BuilderRoot, "other")
				check(os.Mkdir(c.spec.Directory, 0700))
			case "live-client", "retargeted-client":
				pid, cwd := os.Getpid(), c.spec.Directory
				if test == "retargeted-client" {
					pid, cwd = c.leader.PID, t.TempDir()
				} else {
					// The check process predates the claimed client exit.
					c.spec.ClientExit.At = time.Now()
					check(os.Chtimes(server, time.Now(), time.Now()))
				}
				check(os.WriteFile(lock, fmt.Appendf(nil, "pid=%d\nowner=client\ncwd=%s\n", pid, cwd), 0600))
				when := old.Add(time.Hour - time.Minute)
				check(os.Chtimes(lock, when, when))
			case "missing-tool":
				p, err := evidencePath(c.spec.Log)
				check(err)
				check(os.Remove(p))
			case "wrong-launch":
				c.leader.StartID = startTimeOf(old).String()
			case "missing-cmdline":
				check(os.Remove(filepath.Join(server, "cmdline")))
			case "stale-server":
				check(os.Chtimes(server, old, old))
			case "replaced-lock":
				rescan = func() error {
					data, err := os.ReadFile(lock)
					check(err)
					check(os.Rename(lock, lock+".previous"))
					check(os.WriteFile(lock, data, 0600))
					return nil
				}
			case "bad-hint":
				c.spec.Argv = append(c.spec.Argv, "--output_base", base)
				guard.OutputBase = t.TempDir()
			case "live-record":
				check(os.WriteFile(filepath.Join(server, "server.pid.txt"), []byte("123"), 0600))
			case "ordinary-recovery":
				c.spec.ClientExit.Recheck = nil
			case "interrupted":
				c.spec.ClientExit.Code = 8
			case "auto":
				c.onExit = true
			case "ambiguous":
				guard.OutputBase = t.TempDir()
				check(os.WriteFile(filepath.Join(guard.OutputBase, "lock"), []byte("busy"), 0600))
			}
			var err error
			if test == "replaced-lock" {
				err = checkRetiredBazel(t.Context(), c, since, rescan)
			} else {
				err = New(Options{}).checkBazel(t.Context(), c)
			}
			if err == nil || guard.StartupLock != nil {
				t.Fatal("accepted unusable evidence or retained a lock")
			}
		})
	}
}

func TestRetiredBazelBaseLocations(t *testing.T) {
	c, base, since := retiredFixture(t)
	spec := c.spec
	physical, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(base, alias); err != nil {
		t.Fatal(err)
	}
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	roots := bazelDefaultRoots()
	if len(roots) < 2 || !strings.HasPrefix(roots[1], cache+"/") {
		t.Fatalf("unexpected cache roots: %q", roots)
	}
	derived := filepath.Join(roots[1], fmt.Sprintf("%x", md5.Sum([]byte(spec.BuilderRoot))))
	if err := os.MkdirAll(roots[1], 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(base, derived); err != nil {
		t.Fatal(err)
	}
	spec.BazelOutputBase = ""
	for _, flags := range [][]string{nil, {"--output_base", alias}, {"--output_user_root=" + roots[1]}} {
		spec.Argv = append(c.spec.Argv, flags...)
		if got, err := retiredBazelBase(t.Context(), spec, since); err != nil || got.path != physical {
			t.Fatalf("flags %q: base %q error %v", flags, got.path, err)
		}
	}
}

func TestClientRecordIssueIsPassiveAndNeverClearsABlock(t *testing.T) {
	for _, test := range []struct {
		name  string
		delay time.Duration
	}{
		{"after_exit", 5 * 24 * time.Hour},
		{"after_exit", 2 * time.Millisecond},
		{"unexpected_link_count", 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			c, base, since := retiredFixture(t)
			path := filepath.Join(base, "lock")
			if test.delay == 0 {
				if err := os.Link(path, filepath.Join(base, "another-link")); err != nil {
					t.Fatal(err)
				}
			} else {
				updated := c.spec.ClientExit.At.Add(test.delay)
				if err := os.Chtimes(path, updated, updated); err != nil {
					t.Fatal(err)
				}
			}
			before, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			report := New(Options{}).ObserveBazel(t.Context(), c.spec, *c.leader, checkNonJava.Error(), ports.BazelDiagnosticOptions{})
			if report.OutputBase != "later_or_stale_client" || report.ClientRecordIssue != test.name ||
				report.AtExit != "marked_non_java" || report.Observation != "no_live_candidates" ||
				report.IdleProbe != "" || !report.LaunchMatches || !report.ClientRecorded {
				t.Fatalf("unexpected report: %+v", report)
			}
			if ms := report.ClientRecordOffsetMS; test.delay == 0 && ms != nil ||
				test.delay != 0 && (ms == nil || *ms != test.delay.Milliseconds()) {
				t.Fatalf("bad offset: %v", ms)
			}
			after, err := os.Stat(path)
			if err != nil || !os.SameFile(before, after) || after.ModTime() != before.ModTime() || after.Size() != before.Size() {
				t.Fatal("observation changed the client record", err)
			}
			if err := checkRetiredBazel(t.Context(), c, since, func() error { return nil }); bazelReason(err) != "later_or_stale_client" || c.spec.ClientExit.Recheck.StartupLock != nil {
				t.Fatal("invalid client record passed recovery", err)
			}
		})
	}
}

func TestClientRecordIssueUsesHeldDescriptor(t *testing.T) {
	c, base, since := retiredFixture(t)
	path := filepath.Join(base, "lock")
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	start := time.Unix(since.Sec, int64(since.Usec)*1000)
	old := start.Add(-time.Second)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	check := func(want string) {
		t.Helper()
		_, _, err := readBazelClient(base, f, since, c.spec.ClientExit.At)
		var issue *clientRecordMismatch
		if !errors.As(err, &issue) || issue.issue != want {
			t.Fatalf("want %s, got %v", want, err)
		}
		if want == "before_launch" && (issue.offsetMS == nil || *issue.offsetMS != -1000) {
			t.Fatalf("bad offset: %v", issue.offsetMS)
		}
	}
	check("before_launch")
	if err := os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	check("metadata_unavailable")
	if err := os.WriteFile(path, []byte("different file"), 0600); err != nil {
		t.Fatal(err)
	}
	check("file_changed")
}
