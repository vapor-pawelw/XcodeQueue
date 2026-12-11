package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type cleanReport struct {
	SchemaVersion  int   `json:"schema_version"`
	Applied        bool  `json:"applied"`
	EstimatedBytes int64 `json:"estimated_bytes"`
	Entries        []struct {
		Path  string `json:"path"`
		Bytes int64  `json:"bytes"`
		Kind  string `json:"kind"`
	} `json:"entries"`
	Failures []struct {
		Path    string `json:"path"`
		Message string `json:"message"`
	} `json:"failures"`
}

func (f *fixture) clean(args ...string) (cleanReport, result) {
	f.t.Helper()
	r := f.ok(f.task, append([]string{"clean"}, args...)...)
	var report cleanReport
	if err := json.Unmarshal([]byte(r.stdout), &report); err != nil {
		f.t.Fatalf("decode clean report: %v\n%s", err, r)
	}
	if report.SchemaVersion != 1 || report.Entries == nil || report.Failures == nil {
		f.t.Fatalf("clean report shape:\n%s", r)
	}
	return report, r
}

// TestCleanIsNonDestructive registers queue-owned outputs and decoys that
// look like caches. Preview deletes nothing. Apply removes only the
// registered outputs and leaves worktrees, state, logs, caches, symlink
// targets and global agent config intact.
func TestCleanIsNonDestructive(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.task)

	// Job history and logs that cleanup must keep.
	first, _ := f.submit(f.task, nil, fixtureArgv("say=kept-log-line"))
	if job, w := f.waitDone(first); job.Outcome != "succeeded" {
		t.Fatalf("job %+v\n%s", job, w)
	}

	owned := filepath.Join(f.stateDir, "cleanup-outputs")
	writeFile(t, filepath.Join(owned, "DerivedData", "Build", "Products", "App.o"), strings.Repeat("o", 1000))
	writeFile(t, filepath.Join(owned, "DerivedData", "Index", "store"), strings.Repeat("i", 24))
	writeFile(t, filepath.Join(owned, "build-results", "result.json"), "{}\n")
	writeFile(t, filepath.Join(owned, "summary"), "summary\n")
	linkTarget := filepath.Join(f.root, "outside", "target.txt")
	writeFile(t, linkTarget, "symlink target\n")
	if err := os.Symlink(linkTarget, filepath.Join(owned, "DerivedData", "link")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(f.stateDir, "cleanup-outputs.json"), `{"schema_version":1,"outputs":[
		{"name":"DerivedData","kind":"derived_data"},
		{"name":"build-results","kind":"output_directory"},
		{"name":"summary","kind":"artifact"}]}`)

	// Paths outside the queue's owned outputs.
	decoys := map[string]string{
		filepath.Join(f.home, "Library", "Developer", "Xcode", "DerivedData", "Other-abc", "info.plist"): "other project\n",
		filepath.Join(f.home, ".claude", "settings.json"):                                                `{"user":true}` + "\n",
		filepath.Join(f.home, ".codex", "config.toml"):                                                   "model = \"user\"\n",
		filepath.Join(f.home, ".config", "opencode", "opencode.json"):                                    "{}\n",
		filepath.Join(f.repo, ".git", "lfs", "objects", "ab", "cd", "abcdef"):                            "lfs payload\n",
		filepath.Join(f.task, "DerivedData", "untracked.txt"):                                            "task output\n",
		filepath.Join(f.stateDir, "DerivedData", "not-registered"):                                       "state sibling\n",
	}
	for path, content := range decoys {
		writeFile(t, path, content)
	}
	builderBefore := f.checkoutState(f.builder)
	taskBefore := f.checkoutState(f.task)
	stateBefore := readFile(t, filepath.Join(f.stateDir, "state.json"))

	// Cleanup refuses while dispatch is enabled or a job owns the builder.
	if r := f.refuse(f.task, "clean", "--json"); r.stdout != "" || !strings.Contains(r.stderr, "xq pause") {
		t.Fatalf("clean while running:\n%s", r)
	}
	started, release := f.path("a-started"), f.releasePath("a")
	a, _ := f.submit(f.task, nil, fixtureArgv("touch="+started, "await="+release))
	f.awaitFile(started)
	f.ok(f.task, "pause")
	if r := f.refuse(f.task, "clean", "--apply", "--json"); r.stdout != "" || !strings.Contains(r.stderr, a) {
		t.Fatalf("clean with an active job:\n%s", r)
	}
	f.release(release)
	f.waitDone(a)
	f.eventually("ready_to_edit", func() (bool, string) { return f.status().ReadyToEdit, "" })
	stateBefore = readFile(t, filepath.Join(f.stateDir, "state.json"))

	preview, _ := f.clean("--json")
	var names []string
	var total int64
	for _, e := range preview.Entries {
		names = append(names, filepath.Base(e.Path))
		total += e.Bytes
	}
	slices.Sort(names)
	if preview.Applied || !slices.Equal(names, []string{"DerivedData", "build-results", "summary"}) ||
		preview.EstimatedBytes != total || total < 1024 || len(preview.Failures) != 0 {
		t.Fatalf("preview %+v", preview)
	}
	for _, p := range []string{filepath.Join(owned, "DerivedData", "Build", "Products", "App.o"), filepath.Join(owned, "summary"), filepath.Join(owned, "build-results")} {
		if !exists(p) {
			t.Fatalf("preview deleted %s", p)
		}
	}
	if text := f.ok(f.task, "clean"); !strings.Contains(text.stdout, "Cleanup preview") {
		t.Fatalf("plain preview:\n%s", text)
	}
	if got := readFile(t, filepath.Join(f.stateDir, "state.json")); got != stateBefore {
		t.Fatal("preview changed queue state")
	}

	applied, _ := f.clean("--apply", "--json")
	if !applied.Applied || len(applied.Entries) != 3 || len(applied.Failures) != 0 {
		t.Fatalf("apply %+v", applied)
	}
	for _, name := range []string{"DerivedData", "build-results", "summary"} {
		if exists(filepath.Join(owned, name)) {
			t.Errorf("owned output %s survived apply", name)
		}
	}
	if readFile(t, linkTarget) != "symlink target\n" {
		t.Error("symlink target was changed")
	}
	for path, content := range decoys {
		if data, err := os.ReadFile(path); err != nil || string(data) != content {
			t.Errorf("decoy %s changed: %q %v", path, data, err)
		}
	}
	if got := f.checkoutState(f.builder); got != builderBefore {
		t.Errorf("builder changed by cleanup: %+v, want %+v", got, builderBefore)
	}
	if got := f.checkoutState(f.task); got != taskBefore {
		t.Errorf("task worktree changed by cleanup: %+v, want %+v", got, taskBefore)
	}
	if logs := f.ok(f.task, "logs", first); !strings.Contains(logs.stdout, "kept-log-line") {
		t.Errorf("job log lost:\n%s", logs)
	}
	q := f.status()
	if len(q.Jobs) != 2 || !q.ReadyToEdit || q.Builder.Health != "healthy" {
		t.Fatalf("queue after cleanup %+v", q)
	}
	if again, _ := f.clean("--json"); len(again.Entries) != 0 || again.EstimatedBytes != 0 {
		t.Fatalf("preview after apply %+v", again)
	}

	f.ok(f.task, "resume")
	ran := f.path("after-ran")
	next, _ := f.submit(f.task, nil, fixtureArgv("touch="+ran))
	if job, w := f.waitDone(next); job.Outcome != "succeeded" || !exists(ran) {
		t.Fatalf("job after cleanup %+v\n%s", job, w)
	}
	f.waitRefReleased(next)
	f.waitWorkerExit()

	// Main worktree registrations have no dedicated outputs to clean.
	g := newFixture(t)
	g.initQueue(g.task, "--use-main-worktree")
	g.ok(g.task, "pause")
	if r := g.refuse(g.task, "clean", "--json"); !strings.Contains(r.stderr, "dedicated") {
		t.Fatalf("clean in main worktree mode:\n%s", r)
	}
}
