//go:build darwin

package process

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"xcodequeue/internal/model"
)

func TestBazelClientMustBelongToThisWorkspaceAndLaunch(t *testing.T) {
	c, base, since := retiredFixture(t)
	ws, exit := c.spec.BuilderRoot, c.spec.ClientExit.At
	path := filepath.Join(base, "lock")
	if !bazelClientInWindow(base, ws, since, exit) {
		t.Fatal("valid client was not recognized")
	}
	if bazelClientInWindow(base, c.spec.Directory, since, exit) ||
		bazelClientInWindow(base, ws, startTimeOf(exit), exit) ||
		bazelClientInWindow(base, ws, since, exit.Add(-time.Minute)) {
		t.Fatal("used a client from another workspace or time window")
	}
	if err := os.Link(path, path+".link"); err != nil {
		t.Fatal(err)
	}
	if bazelClientInWindow(base, ws, since, exit) {
		t.Fatal("used a shared lock file")
	}
	if err := os.Remove(path + ".link"); err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		fmt.Sprintf("pid=%d\nowner=client\ncwd=%s\n", os.Getpid(), ws),
		fmt.Sprintf("pid=%d\nowner=client\ncwd=%s\n", c.leader.PID, t.TempDir()),
		fmt.Sprintf("pid=%d\nowner=server\ncwd=%s\n", c.leader.PID, ws),
		"missing client",
	} {
		if err := os.WriteFile(path, []byte(line), 0600); err != nil {
			t.Fatal(err)
		}
		if bazelClientInWindow(base, ws, since, time.Now()) {
			t.Fatal("used an active, unrelated or incomplete client record")
		}
	}
}

// No timer sample can observe this client. Both the initial JVM (with
// the launch marker) and its next use (still carrying the old marker)
// must reach the same command-lock check. An unrelated job in the same
// checkout must not reuse the previous client's record.
func TestBazelBetweenSamples(t *testing.T) {
	bazel := os.Getenv("XQ_TEST_BAZEL")
	if bazel == "" {
		t.Skip("set XQ_TEST_BAZEL to a local macOS Bazel executable")
	}
	if !filepath.IsAbs(bazel) {
		t.Fatal("XQ_TEST_BAZEL must be absolute")
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws, home, base := filepath.Join(root, "workspace"), filepath.Join(root, "home"), filepath.Join(root, "base")
	for _, path := range []string{ws, home} {
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"MODULE.bazel", "WORKSPACE"} {
		if err := os.WriteFile(filepath.Join(ws, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	args := []string{"--ignore_all_rc_files", "--output_user_root=" + filepath.Join(root, "cache"), "--output_base=" + base, "--max_idle_secs=60"}
	env := []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "HOME=" + home, "TMPDIR=" + root}
	pidFile := filepath.Join(base, "server", "server.pid.txt")
	t.Cleanup(func() {
		if _, err := os.Stat(pidFile); err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bazel, append(args, "shutdown")...)
			cmd.Dir, cmd.Env = ws, env
			if b, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("stop private fixture: %v: %s", err, b)
			}
		}
	})
	s := New(Options{SamplePeriod: time.Hour, Environ: env})
	var pid string
	for _, step := range []string{"cold", "warm", "unrelated"} {
		t.Run(step, func(t *testing.T) {
			argv := []string{"/bin/zsh", "-fc", `"$@" || exit $?; exit 42`, "ci", bazel}
			argv = append(append(argv, args...), "info", "--nofetch", "workspace")
			if step == "unrelated" {
				argv = []string{"/bin/sh", "-c", "echo 'bazel test //...'; exit 42"}
			}
			spec := newSpec(t, argv)
			spec.Directory, spec.BuilderRoot = ws, ws
			result := wait(t, start(t, s, spec))
			log := readLog(t, s, spec)
			if result.ExitCode == nil || *result.ExitCode != 42 || result.Activity != model.ActivityStopped || result.Diagnostic != nil {
				t.Fatalf("unexpected result %+v\n%s", result, log)
			}
			tools, err := readEvidence(spec.Log)
			want := step != "unrelated"
			if err != nil || recordedBazelClient(tools) != want || strings.Contains(log, "verified idle Bazel server") != want {
				t.Fatalf("wrong tool verdict: %v %v\n%s", tools, err, log)
			}
			if b, err := os.ReadFile(pidFile); err != nil || pid != "" && pid != string(b) {
				t.Fatalf("original server changed: %v", err)
			} else {
				pid = string(b)
			}
		})
	}
}
