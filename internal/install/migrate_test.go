package install

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"xcodequeue/internal/model"
)

func projectFixture(t *testing.T, target string) (Installer, string, string, model.Location) {
	t.Helper()
	i, home, exe := accountFixture(t)
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if r, err := i.Install(root, target); err != nil || len(r.Conflicts) != 0 {
		t.Fatalf("local install: %+v %v", r, err)
	}
	return i, home, exe, model.Location{Worktree: root}
}

func worktreeFiles(t *testing.T, i Installer, home, exe string, loc model.Location, target model.InstallTarget) *WorktreeFiles {
	t.Helper()
	status := i.InspectGlobal(home, exe)
	if err := i.InspectWorktree(home, loc, &status); err != nil {
		t.Fatal(err)
	}
	for _, client := range status.Clients {
		if client.Target == target {
			return client.Worktree
		}
	}
	t.Fatal("client missing from inspection")
	return nil
}

func TestMigrationPreservesOtherHooksAndArchivesOnlyXQ(t *testing.T) {
	for target, config := range map[model.InstallTarget]string{"codex": ".codex/hooks.json", "claude": ".claude/settings.json"} {
		t.Run(string(target), func(t *testing.T) {
			i, home, exe, loc := projectFixture(t, string(target))
			group, err := i.manifest(target)
			if err != nil {
				t.Fatal(err)
			}
			xq := string(group.ConfigEdits[0].Value)
			left, right := `{"matcher":"Write","hooks":[]}`, `{"matcher":"Bash","hooks":[{"command":"echo mine"}]}`
			configFile := func(middle string) string {
				return "{\r\n" + ` "unchanged": 1234567891234567891234, "hooks":{"PreToolUse":[` + middle + "]}}\r\n"
			}
			for _, test := range []struct{ before, after string }{
				{xq, ""}, {xq + ", " + right, " " + right},
				{left + " , " + xq + ", " + right, left + ", " + right}, {left + ", " + xq, left},
			} {
				got, backup, err := withoutProjectHook([]byte(configFile(test.before)), configEditFrom(t, i, group.ConfigEdits[0]))
				if err != nil || string(got) != configFile(test.after) || string(backup) != xq {
					t.Fatalf("splice %q: %q, backup %q, %v", test.before, got, backup, err)
				}
			}
			writeFixture(t, loc.Worktree, config, configFile(left+", "+xq+", "+right))
			preview := worktreeFiles(t, i, home, exe, loc, target)
			if preview == nil || preview.Config != config || len(preview.Paths) != 2 || preview.PreviewToken == "" {
				t.Fatalf("migration preview: %+v", preview)
			}
			contents := fileSnapshots(t, loc.Worktree, preview.Paths)
			r, err := i.MigrateWorktree(home, exe, loc, target, preview.PreviewToken)
			if err != nil || len(r.Archived) != 2 || len(r.Edited) != 1 || r.Backup == "" {
				t.Fatalf("report: %+v err %v", r, err)
			}
			backup := filepath.Join(home, strings.TrimPrefix(r.Backup, "~/"))
			if info, err := os.Stat(backup); err != nil || info.Mode().Perm() != 0700 {
				t.Fatalf("backup permissions %v %v", info, err)
			}
			if got := readFixture(t, backup, "PreToolUse.json"); got != xq {
				t.Fatalf("backup contains unexpected settings %q", got)
			}
			if got := readFixture(t, loc.Worktree, config); got != configFile(left+", "+right) {
				t.Fatalf("unrelated config changed: %q", got)
			}
			for _, name := range preview.Paths {
				if _, err := os.Stat(filepath.Join(loc.Worktree, name)); !os.IsNotExist(err) {
					t.Fatalf("did not retire %s", name)
				}
				if got := readFixture(t, backup, name); !bytes.Equal([]byte(got), contents[name].content) {
					t.Fatalf("backup differs: %s", name)
				}
			}
			if worktreeFiles(t, i, home, exe, loc, target) != nil {
				t.Fatal("unrelated settings mistaken for a worktree installation")
			}
		})
	}
}

func configEditFrom(t *testing.T, i Installer, cfg model.InstallConfig) configEdit {
	t.Helper()
	edit, err := i.prepareEdit(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return edit
}

func TestMigrationRequiresUnmodifiedSettings(t *testing.T) {
	i, home, exe, loc := projectFixture(t, "codex")
	m, _ := i.manifest("codex")
	entry := string(m.ConfigEdits[0].Value)
	for _, entries := range []string{
		entry + "," + entry, strings.Replace(entry, `"timeout": 10`, `"timeout": 20`, 1),
		strings.Replace(entry, `"hooks": [`, `"hooks": [{"type":"command","command":"echo other"},`, 1),
	} {
		config := `{"hooks":{"PreToolUse":[` + entries + `]}}`
		if !json.Valid([]byte(config)) || entries == entry {
			t.Fatal("invalid fixture")
		}
		writeFixture(t, loc.Worktree, ".codex/hooks.json", config)
		preview := worktreeFiles(t, i, home, exe, loc, "codex")
		if preview == nil || preview.PreviewToken != "" || preview.Detail == "" {
			t.Fatalf("custom hook offered for removal: %+v", preview)
		}
	}
	config := `{"hooks":{"PreToolUse":[` + entry + `],"PostToolUse":[` + entry + `]}}`
	writeFixture(t, loc.Worktree, ".codex/hooks.json", config)
	if p := worktreeFiles(t, i, home, exe, loc, "codex"); p == nil || p.PreviewToken != "" || !strings.Contains(p.Detail, "another event") {
		t.Fatalf("script used by another event was offered for removal: %+v", p)
	}
}

func TestMigrationRejectsAccountFilesInProject(t *testing.T) {
	i, home, exe, loc := projectFixture(t, "opencode")
	alias := filepath.Join(t.TempDir(), "home")
	if err := os.Symlink(home, alias); err != nil {
		t.Fatal(err)
	}
	// With the repo at ~/.local/share/xcodequeue, the ordinary OpenCode
	// destinations are outside the tree, but the helper and backups are in it.
	loc.Worktree = filepath.Join(home, ".local/share/xcodequeue")
	if err := os.MkdirAll(filepath.Join(loc.Worktree, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := i.Install(loc.Worktree, "opencode"); err != nil {
		t.Fatal(err)
	}
	preview := worktreeFiles(t, i, alias, exe, loc, "opencode")
	if preview == nil || preview.PreviewToken != "" || !strings.Contains(preview.Detail, "inside this worktree") {
		t.Fatalf("shared helper would be installed in the project: %+v", preview)
	}
}

func TestRemovingADuplicateDoesNotAuthorizeReinstallation(t *testing.T) {
	i, home, exe, loc := projectFixture(t, "opencode")
	if r, err := i.InstallGlobal(home, "opencode", exe); err != nil || len(r.Conflicts) != 0 {
		t.Fatalf("install: %+v %v", r, err)
	}
	preview := worktreeFiles(t, i, home, exe, loc, "opencode")
	plugin := filepath.Join(home, ".config/opencode/plugins/xcodequeue.js")
	if err := os.Remove(plugin); err != nil {
		t.Fatal(err)
	}
	r, err := i.MigrateWorktree(home, exe, loc, "opencode", preview.PreviewToken)
	if !errors.Is(err, errStaleMigration) || r.Backup != "" || len(r.Archived) != 0 {
		t.Fatalf("a removal request became an installation: %+v, %v", r, err)
	}
	if _, err := os.Stat(plugin); !os.IsNotExist(err) {
		t.Fatalf("account plugin was reinstalled: %v", err)
	}
	if _, err := os.Stat(filepath.Join(loc.Worktree, ".opencode/plugins/xcodequeue.js")); err != nil {
		t.Fatalf("lost project plugin: %v", err)
	}
	fresh := worktreeFiles(t, i, home, exe, loc, "opencode")
	if fresh == nil || fresh.PreviewToken == "" || fresh.PreviewToken == preview.PreviewToken {
		t.Fatalf("expected a fresh plan to restore the account integration: %+v", fresh)
	}
	if r, err := i.MigrateWorktree(home, exe, loc, "opencode", fresh.PreviewToken); err != nil || len(r.Archived) == 0 {
		t.Fatalf("freshly approved move failed: %+v %v", r, err)
	}
}

func TestMigrationRefusesStaleOrConflictedPlan(t *testing.T) {
	const plugin = ".opencode/plugins/xcodequeue.js"
	for _, change := range []string{"custom", "replaced", "link", "missing", "account", "directory", "backup", "switched"} {
		t.Run(change, func(t *testing.T) {
			i, home, exe, loc := projectFixture(t, "opencode")
			preview := worktreeFiles(t, i, home, exe, loc, "opencode")
			dest := filepath.Join(loc.Worktree, plugin)
			old := readFixture(t, loc.Worktree, plugin)
			switch change {
			case "custom":
				writeFixture(t, loc.Worktree, plugin, "my plugin")
			case "replaced", "link", "missing":
				if err := os.Rename(dest, dest+".previous"); err != nil {
					t.Fatal(err)
				}
				if change == "replaced" {
					writeFixture(t, loc.Worktree, plugin, old)
				}
				if change == "link" {
					if err := os.Symlink(dest+".previous", dest); err != nil {
						t.Fatal(err)
					}
				}
			case "account":
				writeFixture(t, home, ".config/opencode/plugins/xcodequeue.js", "my account plugin")
			case "directory":
				t.Setenv("OPENCODE_CONFIG_DIR", filepath.Join(home, "other"))
			case "backup":
				writeFixture(t, home, ".local/share/xcodequeue/agents/backups", "keep")
			case "switched":
				_, _, _, loc = projectFixture(t, "opencode")
			}
			if change == "custom" || change == "link" || change == "account" {
				if fresh := worktreeFiles(t, i, home, exe, loc, "opencode"); fresh == nil || fresh.PreviewToken != "" {
					t.Fatalf("expected a manual review: %+v", fresh)
				}
			}
			r, err := i.MigrateWorktree(home, exe, loc, "opencode", preview.PreviewToken)
			if err == nil && len(r.Conflicts) == 0 || len(r.Archived) > 0 {
				t.Fatalf("migrated despite %s: %+v, %v", change, r, err)
			}
			if change != "account" && change != "backup" && !errors.Is(err, errStaleMigration) {
				t.Fatalf("expected a stale review, got %v", err)
			}
			if _, err := os.Stat(filepath.Join(home, accountHelper)); !os.IsNotExist(err) {
				t.Fatalf("installed a helper despite %s", change)
			}
			if change == "backup" {
				if _, err := os.Stat(filepath.Join(home, ".config/opencode/plugins/xcodequeue.js")); !os.IsNotExist(err) {
					t.Fatal("enabled another plugin despite a failed backup")
				}
			}
			if got := readFixture(t, loc.Worktree, ".opencode/skills/xcodequeue/SKILL.md"); got == "" {
				t.Fatal("worktree skill was changed")
			}
		})
	}
}
