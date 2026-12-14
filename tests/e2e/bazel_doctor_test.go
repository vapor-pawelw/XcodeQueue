//go:build darwin

package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"xcodequeue/internal/ports"
)

// Always run from outside the fixture repository, as a diagnostic-only
// binary copied from another Mac would be used. Only an explicit live
// probe can update Bazel's own command log.
func (f *fixture) bazelReport(id, base string, extra ...string) ports.BazelReport {
	t := f.t
	t.Helper()
	args := []string{"-C", f.task, "doctor", "--bazel", id, "--json"}
	args = append(args, extra...)
	probe := slices.Contains(extra, "--probe-idle")
	paths := []string{filepath.Join(f.stateDir, "state.json"), filepath.Join(base, "lock"), filepath.Join(base, "server", "cmdline")}
	if !probe {
		paths = append(paths, filepath.Join(base, "command.log"))
	}
	evidence, err := filepath.Glob(filepath.Join(f.stateDir, "logs", "*.daemons"))
	if err != nil {
		t.Fatal(err)
	}
	paths = append(paths, evidence...)
	location := filepath.Join(f.stateDir, "logs", f.storedJobID(id)+".bazel")
	if exists(location) {
		paths = append(paths, location)
	}
	files := make(map[string]os.FileInfo)
	for _, path := range paths {
		info, err := os.Stat(path)
		if os.IsNotExist(err) && filepath.Base(path) == "command.log" {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		files[path] = info
	}
	out := f.ok(f.home, args...)
	var report ports.BazelReport
	if err := json.Unmarshal([]byte(out.stdout), &report); err != nil || report.Job != id || report.SchemaVersion != 1 || probe != (report.IdleProbe != "") ||
		!report.LaunchMatches || out.stderr != "" || strings.Contains(out.stdout, "/private/") || strings.Contains(out.stdout, f.root) ||
		strings.Contains(out.stdout, "--") || strings.Contains(out.stdout, "token") || strings.Contains(out.stdout, "ready_to_edit") {
		t.Fatalf("unexpected support report: %s", out)
	}
	for path, before := range files {
		info, err := os.Stat(path)
		if err != nil || !os.SameFile(info, before) || before.ModTime() != info.ModTime() || before.Size() != info.Size() {
			t.Fatalf("report changed %s", filepath.Base(path))
		}
	}
	t.Logf("Bazel report %s", strings.TrimSpace(out.stdout))
	return report
}

func (f *fixture) checkLiveBazelReport(id, base, commit, token string, pid int) {
	t := f.t
	t.Helper()
	f.waitWorkerExit()
	check := func(want string) {
		t.Helper()
		if got := f.bazelReport(id, base, "--probe-idle"); got.Observation != "live_records_match" || got.IdleProbe != want {
			t.Fatalf("expected %s, got %+v", want, got)
		}
		if f.job(id).RecheckToken != token || !alive(pid) || f.jobRef(id) != commit || f.checkoutState(f.builder).Head != commit {
			t.Fatal("live probe changed the block, pin, server or builder")
		}
	}
	// Never displace a worker or join an activation in progress.
	for _, name := range []string{"worker-startup.lock", "worker.lock"} {
		lock, err := os.Open(filepath.Join(f.stateDir, name))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = lock.Close() })
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			t.Fatal(err)
		}
		check("worker_busy")
		lock.Close()
	}
	check("idle_confirmed")
}
