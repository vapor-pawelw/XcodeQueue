package install

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"xcodequeue/internal/model"
)

func TestInstallOne(t *testing.T) {
	installer, root := fixtureInstaller(t), t.TempDir()
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeFixture(t, home, ".claude/settings.json", "{\"global\":true}\n")
	writeFixture(t, root, "CLAUDE.md", "Project-specific build instructions.\n")
	report, err := installer.Install(root, "claude")
	want := []string{
		".claude/hooks/xcodequeue-pre-command.sh",
		".claude/settings.json",
		".claude/skills/xcodequeue/SKILL.md",
	}
	if err != nil || len(report.Conflicts) != 0 || !slices.Equal(report.Changed, want) ||
		len(report.TrustSteps) != 1 || report.TrustSteps[0].Target != model.InstallClaude {
		t.Fatalf("install Claude: %+v, %v", report, err)
	}
	hook := want[0]
	info, err := os.Stat(filepath.Join(root, hook))
	if err != nil || info.Mode().Perm()&0100 == 0 {
		t.Fatalf("expected executable hook: %v, %v", info, err)
	}
	skill := readFixture(t, root, want[2])
	if skill != readFixture(t, "../..", SkillSource) ||
		report.RepositoryInstructions != readFixture(t, "../..", InstructionSource) {
		t.Fatal("shared assets differ from their canonical sources")
	}
	if readFixture(t, root, "CLAUDE.md") != "Project-specific build instructions.\n" {
		t.Fatal("repository instructions changed")
	}
	if readFixture(t, home, ".claude/settings.json") != "{\"global\":true}\n" {
		t.Fatal("global settings changed")
	}
	if _, err := os.Stat(filepath.Join(root, ".codex")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unselected agent directory exists: %v", err)
	}
}

func TestInstallAllAndRerun(t *testing.T) {
	installer, root := fixtureInstaller(t), t.TempDir()
	const claudeSettings = `{
  "permissions": {"allow": ["Bash(git status)"]},
  "hooks": {"PreToolUse": [{"matcher": "Bash", "hooks": [{"type":"command","command":"./custom"}]}]}
}
`
	const opencodeSettings = "{\r\n" +
		"  // Existing plugin, and trailing comma.\r\n" +
		"  \"plugin\": [\r\n" +
		"    \"other-plugin\", // Leave this comment here.\r\n" +
		"  ],\r\n" +
		"  \"model\": \"example//model\", /* contains a comma, too */\r\n" +
		"}\r\n"
	writeFixture(t, root, ".claude/settings.json", claudeSettings)
	writeFixture(t, root, "opencode.jsonc", opencodeSettings)

	first, err := installer.Install(root, "all")
	if err != nil || len(first.Conflicts) != 0 || len(first.Changed) != 8 || len(first.Unchanged) != 0 ||
		len(first.TrustSteps) != 2 || !slices.Contains(first.Changed, ".agents/skills/xcodequeue/SKILL.md") {
		t.Fatalf("install all: %+v, %v", first, err)
	}
	content := readFixture(t, root, ".claude/settings.json")
	if !strings.Contains(content, `"permissions": {"allow": ["Bash(git status)"]}`) ||
		!strings.Contains(content, `{"matcher": "Bash", "hooks": [{"type":"command","command":"./custom"}]}`) {
		t.Fatalf("existing settings were not preserved: %s", content)
	}
	const insertedPlugin = "    \"./.opencode/xcodequeue.ts\",\r\n"
	if got := strings.Replace(readFixture(t, root, "opencode.jsonc"), insertedPlugin, "", 1); got != opencodeSettings {
		t.Fatalf("unrelated JSONC text changed: %q", got)
	}
	before := fileSnapshots(t, root, first.Changed)
	second, err := installer.Install(root, "all")
	if err != nil || len(second.Changed) != 0 || len(second.Conflicts) != 0 || !slices.Equal(second.Unchanged, first.Changed) {
		t.Fatalf("rerun: %+v, %v", second, err)
	}
	for name, snapshot := range fileSnapshots(t, root, second.Unchanged) {
		original := before[name]
		if !bytes.Equal(snapshot.content, original.content) || !os.SameFile(snapshot.info, original.info) {
			t.Errorf("rerun rewrote %s", name)
		}
	}
}

func TestInstallConfigConflictsPreserveOriginal(t *testing.T) {
	tests := []struct {
		name, content, reason string
	}{
		{"malformed", `{"hooks": {"PreToolUse": } }`, "invalid JSON"},
		{"duplicate keys", `{"hooks":{},"hooks":{}}`, "duplicate JSON object key"},
		{"container", `{"hooks":{"PreToolUse":{}}}`, "must be an array"},
		{"identity", `{"hooks":{"PreToolUse":[{"matcher":"Custom","hooks":[{"command":"\"$CLAUDE_PROJECT_DIR/.claude/hooks/xcodequeue-pre-command.sh\""}]}]}}`, "same identity"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			installer, root := fixtureInstaller(t), t.TempDir()
			const name = ".claude/settings.json"
			writeFixture(t, root, name, test.content)
			// A successful earlier edit must not reach disk if another edit to
			// the same config conflicts.
			manifest := &installer.Manifests[0]
			if test.name != "malformed" && test.name != "duplicate keys" {
				manifest.ConfigEdits = append([]model.InstallConfig{{
					Path: name, Format: model.ConfigJSON, Key: []string{"new", "literal.key"},
					Action: model.ConfigSet, Value: json.RawMessage("true"),
				}}, manifest.ConfigEdits...)
			}
			report, err := installer.Install(root, "claude")
			if err != nil || len(report.Conflicts) != 1 || report.Conflicts[0].Path != name ||
				!strings.Contains(report.Conflicts[0].Reason, test.reason) || report.Conflicts[0].Resolution == "" {
				t.Fatalf("expected config conflict: %+v, %v", report, err)
			}
			if got := readFixture(t, root, name); got != test.content {
				t.Fatalf("original config was changed: %s", got)
			}
		})
	}
}

func TestSkillOverridesBelongInAnIndependentSkill(t *testing.T) {
	const managed = ".agents/skills/xcodequeue/SKILL.md"
	const custom = ".agents/skills/atlas-build/SKILL.md"
	const rule = "XQ-Override job-title = Use the issue key and scheme.\n"
	var shared string
	for _, scope := range []string{"account", "worktree"} {
		i, root, exe := accountFixture(t)
		install := func() (Report, error) {
			if scope == "account" {
				return i.InstallGlobal(root, "codex", exe)
			}
			return i.Install(root, "codex")
		}
		writeFixture(t, root, custom, rule)
		for range 2 {
			if r, err := install(); err != nil || len(r.Conflicts) != 0 {
				t.Fatalf("%s install: %+v, %v", scope, r, err)
			}
		}
		skill := readFixture(t, root, managed)
		_, section, found := strings.Cut(skill, "## Work with the user's tools and skills\n")
		guide, _, _ := strings.Cut(section, "\n## ")
		if !found || (shared != "" && guide != shared) {
			t.Fatalf("%s has missing or inconsistent guidance about other skills", scope)
		}
		shared = guide
		for _, want := range []string{"Do not edit", "separate", "prefer the other skill", "once per distinct conflict", "XQ-Override", "only", "UDID"} {
			if !strings.Contains(guide, want) {
				t.Errorf("%s missing guidance for %q", scope, want)
			}
		}
		// If a local rule did land in the managed file, preserve both
		// copies and explain where the rule belongs on the next update.
		writeFixture(t, root, managed, skill+rule)
		r, err := install()
		if err != nil || len(r.Conflicts) == 0 || r.Conflicts[0].Path != managed ||
			!strings.Contains(r.Conflicts[0].Resolution, "separate skill") {
			t.Fatalf("%s expected skill conflict with recovery advice: %+v, %v", scope, r, err)
		}
		if readFixture(t, root, custom) != rule || readFixture(t, root, managed) != skill+rule {
			t.Fatalf("%s overwrote local instructions", scope)
		}
	}
}

func TestInstallPreservesCustomAssetAndSkipsRegistration(t *testing.T) {
	installer, root := fixtureInstaller(t), t.TempDir()
	const hook = ".claude/hooks/xcodequeue-pre-command.sh"
	writeFixture(t, root, hook, "#!/bin/sh\necho custom\n")
	report, err := installer.Install(root, "all")
	if err != nil || len(report.Conflicts) != 2 || report.Conflicts[0].Path != hook ||
		report.Conflicts[1].Path != ".claude/settings.json" || len(report.Changed) != 6 ||
		!strings.Contains(report.Conflicts[0].Resolution, hook) {
		t.Fatalf("expected isolated asset conflict: %+v, %v", report, err)
	}
	if got := readFixture(t, root, hook); got != "#!/bin/sh\necho custom\n" {
		t.Fatalf("custom hook was changed: %s", got)
	}
	if _, err := os.Stat(filepath.Join(root, ".claude/settings.json")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("custom hook should not have been registered: %v", err)
	}
}

func TestInstallRejectsSymlink(t *testing.T) {
	installer, root, outside := fixtureInstaller(t), t.TempDir(), t.TempDir()
	const original = "{}\n"
	writeFixture(t, outside, "settings.json", original)
	if err := os.Symlink(outside, filepath.Join(root, ".claude")); err != nil {
		t.Fatal(err)
	}
	report, err := installer.Install(root, "claude")
	if err != nil || len(report.Changed) != 0 || len(report.Conflicts) != 3 {
		t.Fatalf("symlink install: %+v, %v", report, err)
	}
	entries, err := os.ReadDir(outside)
	if err != nil || len(entries) != 1 || readFixture(t, outside, "settings.json") != original {
		t.Fatalf("external directory was changed: %v, %v", entries, err)
	}
}

func TestInstallValidatesManifestsBeforeWriting(t *testing.T) {
	tests := []struct {
		name, selector string
		change         func(*Installer)
	}{
		{"unknown target", "--global", func(*Installer) {}},
		{"missing target", "all", func(i *Installer) { i.Manifests = i.Manifests[:2] }},
		{"traversal", "all", func(i *Installer) { i.Manifests[2].SkillDestination = "../outside.md" }},
		{"git metadata", "all", func(i *Installer) { i.Manifests[2].SkillDestination = ".GiT/config" }},
		{"conflicting destinations", "all", func(i *Installer) {
			i.Manifests[2].Files[0].Destination = i.Manifests[1].Files[0].Destination
		}},
		{"invalid match", "all", func(i *Installer) { i.Manifests[0].ConfigEdits[0].Match = []string{"unknown"} }},
		{"missing TOML codec", "all", func(i *Installer) { i.Manifests[1].ConfigEdits[0].Format = model.ConfigTOML }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			installer, root := fixtureInstaller(t), t.TempDir()
			test.change(&installer)
			report, err := installer.Install(root, test.selector)
			if err == nil || !reflect.DeepEqual(report, Report{}) {
				t.Fatalf("expected a preflight error: %+v, %v", report, err)
			}
			entries, err := os.ReadDir(root)
			if err != nil || len(entries) != 0 {
				t.Fatalf("invalid manifest wrote files: %v, %v", entries, err)
			}
		})
	}
}

func TestConcurrentInstallers(t *testing.T) {
	installer, root := fixtureInstaller(t), t.TempDir()
	var group sync.WaitGroup
	results := make(chan Report, 2)
	for range 2 {
		group.Go(func() {
			report, err := installer.Install(root, "claude")
			if err != nil || len(report.Conflicts) != 0 {
				t.Errorf("concurrent install: %+v, %v", report, err)
			}
			results <- report
		})
	}
	group.Wait()
	close(results)
	counts := []int{}
	for report := range results {
		counts = append(counts, len(report.Changed))
	}
	slices.Sort(counts)
	if !slices.Equal(counts, []int{0, 3}) {
		t.Fatalf("expected one install and one no-op, got %v", counts)
	}
}

func fixtureInstaller(t *testing.T) Installer {
	t.Helper()
	assets := fstest.MapFS{
		SkillSource:       {Data: []byte(readFixture(t, "../..", SkillSource))},
		InstructionSource: {Data: []byte(readFixture(t, "../..", InstructionSource))},
	}
	i := Installer{Assets: assets}
	for _, name := range []string{"../../testdata/contracts/install-manifest.json", "testdata/codex.json", "testdata/opencode.json"} {
		var manifest model.InstallManifest
		if err := json.Unmarshal([]byte(readFixture(t, ".", name)), &manifest); err != nil {
			t.Fatal(err)
		}
		for _, file := range manifest.Files {
			assets[file.Source] = &fstest.MapFile{Data: []byte("fixture for " + file.Source + "\n")}
		}
		i.Manifests = append(i.Manifests, manifest)
	}
	return i
}

func fileSnapshots(t *testing.T, root string, names []string) map[string]destination {
	t.Helper()
	snapshots := make(map[string]destination)
	worktree, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer worktree.Close()
	for _, name := range names {
		file, err := readDestination(worktree, name)
		if err != nil || file.info == nil {
			t.Fatalf("read %s: %v", name, err)
		}
		snapshots[name] = file
	}
	return snapshots
}

func writeFixture(t *testing.T, root, name, content string) {
	t.Helper()
	filename := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(filename), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func readFixture(t *testing.T, root, name string) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(root, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}
