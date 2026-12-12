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
	SchemaVersion  int    `json:"schema_version"`
	PreviewToken   string `json:"preview_token"`
	Applied        bool   `json:"applied"`
	EstimatedBytes int64  `json:"estimated_bytes"`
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

// Exercise the real producer. No fixture inventory tells xq what to delete.
func TestCleanGuardedPoolOutputs(t *testing.T) {
	f := newFixture(t)
	f.initPool()
	f.ok(f.task, "pause")
	var jobs, releases []string
	for _, name := range []string{"a", "b"} {
		release := f.releasePath(name)
		releases = append(releases, release)
		argv := []string{"/bin/sh", "-ec", `
			mkdir -p "$XQ_SLOT_OUTPUT_DIR/DerivedData"
			printf %s "$XQ_BUILDER_SLOT" > "$XQ_SLOT_OUTPUT_DIR/DerivedData/marker"
			exec "$@"
		`, "build"}
		argv = append(argv, fixtureArgv("touch="+f.path(name), "await="+release)...)
		ref, _ := f.submit(f.task, []string{"--isolated"}, argv)
		jobs = append(jobs, ref)
	}
	f.ok(f.repo, "resume")
	f.awaitFile(f.path("a"))
	f.awaitFile(f.path("b"))
	f.ok(f.repo, "pause")
	for i, ref := range jobs {
		f.release(releases[i])
		if job, result := f.waitDone(ref); job.Outcome != "succeeded" {
			t.Fatalf("marker job %+v\n%s", job, result)
		}
	}
	slots := f.poolStatus().Builders
	first, _ := f.clean("--json")
	if first.PreviewToken == "" || first.Applied || len(first.Entries) != len(slots) || first.EstimatedBytes != 12 {
		t.Fatalf("pool preview %+v", first)
	}
	for i, slot := range slots {
		entry := first.Entries[i]
		if entry.Path != slot.OutputDir || entry.Kind != "output_directory" || entry.Bytes != 6 {
			t.Fatalf("entry %+v for %+v", entry, slot)
		}
	}

	// A token is valid only for the reviewed queue. Try a populated second
	// repository so a fallback to an ordinary apply would destroy evidence.
	other := newFixture(t)
	other.initQueue(other.task)
	other.ok(other.repo, "pause")
	foreign := filepath.Join(other.stateDir, "cleanup-outputs", "keep")
	writeFile(t, foreign, "do not remove")
	writeFile(t, filepath.Join(other.stateDir, "cleanup-outputs.json"),
		`{"schema_version":1,"outputs":[{"name":"keep","kind":"artifact"}]}`)
	guarded := []string{"clean", "--apply", "--if-preview", first.PreviewToken, "--json"}
	if result := other.refuse(other.repo, guarded...); result.stdout != "" || !strings.Contains(result.stderr, "preview changed") ||
		readFile(t, foreign) != "do not remove" || !other.status().ReadyToEdit {
		t.Fatalf("wrong-repository apply: %s", result)
	}

	added := filepath.Join(slots[1].OutputDir, "DerivedData", "new")
	writeFile(t, added, "new")
	if result := f.refuse(f.repo, guarded...); result.stdout != "" || !strings.Contains(result.stderr, "preview changed") ||
		readFile(t, added) != "new" || !f.poolStatus().ReadyToEdit {
		t.Fatalf("stale apply: %s", result)
	}
	for _, slot := range slots {
		if readFile(t, filepath.Join(slot.OutputDir, "DerivedData", "marker")) != slot.ID {
			t.Fatalf("stale apply changed %s", slot.OutputDir)
		}
	}
	fresh, _ := f.clean("--json")
	if fresh.EstimatedBytes != 15 || fresh.PreviewToken == first.PreviewToken {
		t.Fatalf("fresh preview %+v", fresh)
	}
	applied, _ := f.clean("--apply", "--if-preview", fresh.PreviewToken, "--json")
	if !applied.Applied || !slices.Equal(applied.Entries, fresh.Entries) || len(applied.Failures) != 0 {
		t.Fatalf("guarded apply %+v", applied)
	}
	for _, slot := range slots {
		if exists(slot.OutputDir) || !exists(filepath.Join(slot.Path, ".git")) {
			t.Fatalf("unexpected result for %+v", slot)
		}
	}

	// A manually recreated slot is still usable but never adopted.
	manual := filepath.Join(slots[0].OutputDir, "manual")
	writeFile(t, manual, "kept")
	f.ok(f.repo, "resume")
	next, _ := f.submit(f.task, nil, fixtureArgv("slot-output=more"))
	if job, result := f.waitDone(next); job.Outcome != "succeeded" {
		t.Fatalf("reuse job %+v\n%s", job, result)
	}
	f.ok(f.repo, "pause")
	if report, _ := f.clean("--apply", "--json"); len(report.Entries) != 0 || readFile(t, manual) != "kept" {
		t.Fatalf("manual directory was adopted: %+v", report)
	}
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
