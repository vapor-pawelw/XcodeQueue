//go:build darwin

package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"xcodequeue/internal/ports"
)

// Always run from outside the fixture repository, as a diagnostic-only
// binary copied from another Mac would be used. The observation must not
// change either the recorded queue or the last Bazel command.
func (f *fixture) bazelReport(id, base string, extra ...string) ports.BazelReport {
	t := f.t
	t.Helper()
	args := []string{"-C", f.task, "doctor", "--bazel", id, "--json"}
	args = append(args, extra...)
	paths := []string{filepath.Join(f.stateDir, "state.json"), filepath.Join(base, "command.log"), filepath.Join(base, "lock"), filepath.Join(base, "server", "cmdline")}
	evidence, err := filepath.Glob(filepath.Join(f.stateDir, "logs", "*.daemons"))
	if err != nil {
		t.Fatal(err)
	}
	paths = append(paths, evidence...)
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
	if err := json.Unmarshal([]byte(out.stdout), &report); err != nil || report.Job != id || report.SchemaVersion != 1 ||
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
