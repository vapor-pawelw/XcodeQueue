package install

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"xcodequeue/integrations"
)

func TestAccountInstallDoesNotDuplicateRegroupedHooks(t *testing.T) {
	for target, config := range map[string]string{"claude": ".claude/settings.json", "codex": ".codex/hooks.json"} {
		t.Run(target, func(t *testing.T) {
			i, home, exe := accountFixture(t)
			if r, err := i.InstallGlobal(home, target, exe); err != nil || len(r.Conflicts) != 0 {
				t.Fatalf("install: %+v %v", r, err)
			}
			var settings map[string]map[string][]map[string]any
			if err := json.Unmarshal([]byte(readFixture(t, home, config)), &settings); err != nil {
				t.Fatal(err)
			}
			group := settings["hooks"]["PreToolUse"][0]
			check := func(groups ...map[string]any) {
				t.Helper()
				settings["hooks"]["PreToolUse"] = groups
				custom, err := json.Marshal(settings)
				if err != nil {
					t.Fatal(err)
				}
				writeFixture(t, home, config, string(custom))
				r, err := i.InstallGlobal(home, target, exe)
				if err != nil || len(r.Conflicts) != 1 || r.Conflicts[0].Path != config || len(r.Changed) != 0 {
					t.Fatalf("expected a conflict for a duplicate or regrouped hook: %+v %v", r, err)
				}
				if readFixture(t, home, config) != string(custom) {
					t.Fatal("modified the custom hook group")
				}
			}
			check(group, group)
			group["hooks"] = append([]any{map[string]any{"type": "command", "command": "echo user"}}, group["hooks"].([]any)...)
			check(group)
		})
	}
}

func accountFixture(t *testing.T) (Installer, string, string) {
	t.Helper()
	for _, key := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "XDG_CONFIG_HOME", "OPENCODE_CONFIG_DIR"} {
		t.Setenv(key, "")
	}
	assets, manifests, err := integrations.Load()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writeFixture(t, dir, "xq", "test helper v1")
	return Installer{Assets: assets, Manifests: manifests}, t.TempDir(), filepath.Join(dir, "xq")
}

func TestAccountInstallUpdatesOnlyOwnedFiles(t *testing.T) {
	i, home, exe := accountFixture(t)
	const skill = ".agents/skills/xcodequeue/SKILL.md"
	const config = ".codex/hooks.json"
	first, err := i.InstallGlobal(home, "codex", exe)
	if err != nil || len(first.Conflicts) > 0 || !slices.Equal(first.Changed, []string{skill, config, accountRecord, accountHelper}) {
		t.Fatalf("first: %+v %v", first, err)
	}
	snap := fileSnapshots(t, home, first.Changed)
	for name, file := range snap {
		if file.info.Mode().Perm()&0077 != 0 {
			t.Errorf("%s must be private: %v", name, file.info.Mode())
		}
	}
	again, err := i.InstallGlobal(home, "codex", exe)
	if err != nil || len(again.Changed) > 0 || !slices.Equal(again.Unchanged, first.Changed) {
		t.Fatalf("reinstall: %+v %v", again, err)
	}
	for name, current := range fileSnapshots(t, home, first.Changed) {
		old := snap[name].info
		if !os.SameFile(old, current.info) || !old.ModTime().Equal(current.info.ModTime()) {
			t.Errorf("reinstall rewrote %s", name)
		}
	}
	writeFixture(t, filepath.Dir(exe), "xq", "test helper v2")
	next, err := i.InstallGlobal(home, "claude", exe)
	if err != nil || !slices.Contains(next.Changed, accountHelper) || readFixture(t, home, accountHelper) != "test helper v2" {
		t.Fatalf("upgrade: %+v %v", next, err)
	}
	writeFixture(t, home, skill, "my notes")
	if err := os.Remove(filepath.Join(home, config)); err != nil {
		t.Fatal(err)
	}
	conflict, err := i.InstallGlobal(home, "codex", exe)
	if err != nil || len(conflict.Conflicts) != 2 || readFixture(t, home, skill) != "my notes" {
		t.Fatalf("modified skill: %+v %v", conflict, err)
	}
	if _, err := os.Stat(filepath.Join(home, config)); !os.IsNotExist(err) {
		t.Fatal("enabled a hook after skill conflict")
	}
	writeFixture(t, home, accountHelper, "replacement")
	conflict, err = i.InstallGlobal(home, "opencode", exe)
	if err != nil || len(conflict.Conflicts) != 1 || len(conflict.Changed) != 0 || readFixture(t, home, accountHelper) != "replacement" {
		t.Fatalf("modified helper: %+v %v", conflict, err)
	}
}

func TestAccountInstallPreservesUserFiles(t *testing.T) {
	for _, name := range []string{accountRecord, accountHelper, ".codex/hooks.json", ".agents/skills/xcodequeue/SKILL.md", ".config/opencode/plugins/xcodequeue.js"} {
		t.Run(name, func(t *testing.T) {
			i, home, exe := accountFixture(t)
			writeFixture(t, home, name, "my contents")
			if name == accountHelper {
				if err := os.Chmod(filepath.Join(home, name), 0700); err != nil {
					t.Fatal(err)
				}
			}
			r, err := i.InstallGlobal(home, "all", exe)
			if err != nil || len(r.Conflicts) == 0 || readFixture(t, home, name) != "my contents" {
				t.Fatalf("overwrote %s: %+v %v", name, r, err)
			}
		})
	}
}

func TestAccountInstallSupportsPersonalConfigLocations(t *testing.T) {
	i, home, exe := accountFixture(t)
	t.Setenv("CODEX_HOME", filepath.Join(home, "My Codex"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, "profiles", "Claude"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	r, err := i.InstallGlobal(home, "all", exe)
	if err != nil || len(r.Conflicts) != 0 {
		t.Fatalf("%+v %v", r, err)
	}
	for _, name := range []string{".agents/skills/xcodequeue/SKILL.md", "My Codex/hooks.json", "profiles/Claude/skills/xcodequeue/SKILL.md", "profiles/Claude/settings.json", "config/opencode/plugins/xcodequeue.js"} {
		if !slices.Contains(r.Changed, name) {
			t.Errorf("missing %s: %+v", name, r)
		}
	}
	t.Setenv("OPENCODE_CONFIG_DIR", filepath.Join(home, "custom"))
	r, err = i.InstallGlobal(home, "opencode", exe)
	if err != nil || len(r.Conflicts) > 0 || !slices.Contains(r.Changed, "custom/plugins/xcodequeue.js") {
		t.Fatalf("OpenCode directory: %+v %v", r, err)
	}
}

func TestAccountInstallConfinesPaths(t *testing.T) {
	i, home, exe := accountFixture(t)
	outside := t.TempDir()
	for _, dir := range []string{"../dir", outside, filepath.Join(home, ".git"), home + "/link/../dir", home} {
		t.Setenv("CODEX_HOME", dir)
		r, err := i.InstallGlobal(home, "codex", exe)
		if err == nil || len(r.Changed) > 0 {
			t.Fatalf("%s: %+v %v", dir, r, err)
		}
	}
	t.Setenv("CODEX_HOME", "")
	if err := os.Symlink(outside, filepath.Join(home, ".local")); err != nil {
		t.Fatal(err)
	}
	r, err := i.InstallGlobal(home, "codex", exe)
	if err != nil || len(r.Conflicts) == 0 || len(r.Changed) != 0 {
		t.Fatalf("%+v %v", r, err)
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Fatal("wrote outside home")
	}
}

func TestConcurrentAccountInstall(t *testing.T) {
	i, home, exe := accountFixture(t)
	var wg sync.WaitGroup
	for _, target := range []string{"codex", "opencode", "claude", "codex", "all"} {
		wg.Go(func() {
			r, err := i.InstallGlobal(home, target, exe)
			if err != nil || len(r.Conflicts) > 0 {
				t.Errorf("%s: %+v %v", target, r, err)
			}
		})
	}
	wg.Wait()
	for _, name := range []string{".codex/hooks.json", ".claude/settings.json"} {
		if strings.Count(readFixture(t, home, name), "hook pre-tool-use") != 1 {
			t.Fatalf("duplicate or missing hook in %s", name)
		}
	}
	final, err := i.InstallGlobal(home, "all", exe)
	if err != nil || len(final.Changed) != 0 || len(final.Unchanged) != 8 {
		t.Fatalf("%+v %v", final, err)
	}
}

func TestInspectAccountIsPassiveAndMatchesInstaller(t *testing.T) {
	i, home, exe := accountFixture(t)
	check := func(states ...string) {
		t.Helper()
		s := i.InspectGlobal(home, exe)
		if len(s.Clients) != 3 || s.SchemaVersion != 1 || s.Helper != "~/"+accountHelper {
			t.Fatalf("unexpected report: %+v", s)
		}
		for j, client := range s.Clients {
			if client.State != states[j] || len(client.Paths) != 2 && client.State != "unavailable" {
				t.Errorf("want %s, got %+v", states[j], client)
			}
		}
	}
	check("missing", "missing", "missing")
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
		t.Fatal("inspection wrote to a new home")
	}
	r, err := i.InstallGlobal(home, "codex", exe)
	if err != nil || len(r.Conflicts) > 0 {
		t.Fatalf("%+v %v", r, err)
	}
	check("missing", "installed", "missing")
	writeFixture(t, filepath.Dir(exe), "xq", "test helper v2")
	writeFixture(t, home, ".claude/settings.json", "not a JSON object")
	t.Setenv("OPENCODE_CONFIG_DIR", t.TempDir())
	before := fileSnapshots(t, home, r.Changed)
	check("conflict", "update", "unavailable")
	for name, current := range fileSnapshots(t, home, r.Changed) {
		if !os.SameFile(before[name].info, current.info) || !before[name].info.ModTime().Equal(current.info.ModTime()) {
			t.Errorf("inspection rewrote %s", name)
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".claude/skills")); !os.IsNotExist(err) {
		t.Fatal("inspection installed a skill")
	}
	r, err = i.InstallGlobal(home, "codex", exe)
	if err != nil || len(r.Conflicts) > 0 {
		t.Fatalf("%+v %v", r, err)
	}
	check("conflict", "installed", "unavailable")
}
