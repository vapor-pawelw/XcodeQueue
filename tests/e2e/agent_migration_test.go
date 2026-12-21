package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"xcodequeue/internal/install"
)

func TestAccountMigrationIsExplicitAndBoundToTheReviewedWorktree(t *testing.T) {
	f := newFixture(t)
	f.ok(f.task, "install", "all")
	f.ok(f.repo, "install", "opencode")
	f.ok(f.other, "install", "--global", "opencode")
	main, task := integrationFiles(t, f.repo), integrationFiles(t, f.task)
	if got := f.ok(f.root, "agents", "--json"); strings.Contains(got.stdout, "worktree_root") {
		t.Fatal(got)
	}
	for _, args := range [][]string{
		{"agents", "--worktree", "--worktree"}, {"agents", "--json", "--json"},
		{"install", "--global", "all", "--migrate-worktree", "x"},
		{"install", "opencode", "--migrate-worktree", "x"},
		{"install", "--global", "opencode", "--migrate-worktree", ""},
		{"install", "--global", "opencode", "--migrate-worktree"},
	} {
		if got := f.run(f.task, args...); got.code != 2 {
			t.Fatalf("%v: %v", args, got)
		}
	}
	if got := f.run(f.root, "agents", "--worktree"); got.code == 0 {
		t.Fatal(got)
	}
	var report install.AccountStatus
	got := f.ok(f.root, "-C", filepath.Join(f.task, "app"), "agents", "--worktree", "--json")
	if err := json.Unmarshal([]byte(got.stdout), &report); err != nil || len(report.Clients) != 3 || report.WorktreeRoot != f.task {
		t.Fatalf("%s: %v", got, err)
	}
	text := f.ok(f.task, "agents", "--worktree")
	for _, c := range report.Clients {
		if c.Worktree == nil || c.Worktree.PreviewToken == "" || !strings.Contains(text.stdout, c.Worktree.PreviewToken) {
			t.Fatalf("no matching confirmation for %+v in %s", c, text)
		}
	}
	if fmt.Sprint(integrationFiles(t, f.task)) != fmt.Sprint(task) {
		t.Fatal("preview edited project integrations")
	}
	for _, c := range report.Clients {
		args := []string{"install", "--global", string(c.Target), "--migrate-worktree", c.Worktree.PreviewToken}
		if wrong := f.run(f.repo, args...); wrong.code == 0 {
			t.Fatal(wrong)
		}
		next := f.ok(f.task, args...)
		if !strings.Contains(next.stdout, "Backup ~/.local/share/xcodequeue/agents/backups/") ||
			!strings.Contains(next.stdout, "Archived ") {
			t.Fatal(next)
		}
		if replay := f.run(f.task, args...); replay.code == 0 {
			t.Fatal("accepted a stale preview")
		}
	}
	if fmt.Sprint(integrationFiles(t, f.repo)) != fmt.Sprint(main) || exists(filepath.Join(f.home, ".local/state/xcodequeue")) {
		t.Fatal("migration changed another worktree or created queue state")
	}
	if text := f.ok(f.task, "agents", "--worktree"); !strings.Contains(text.stdout, "No XcodeQueue project files") || strings.Count(text.stdout, "installed") != 3 {
		t.Fatal(text)
	}

	if node, err := exec.LookPath("node"); err == nil {
		// A stale account plugin must not redirect to another xq via PATH or
		// XQ_BIN. The real classifier would pass a build in this unrelated repo.
		helper := filepath.Join(f.home, ".local/share/xcodequeue/agents/xq")
		if err := os.Rename(helper, helper+".away"); err != nil {
			t.Fatal(err)
		}
		plugin := filepath.Join(f.home, ".config/opencode/plugins/xcodequeue.js")
		result := f.runBinary(f.other, []string{"XQ_BIN=" + f.xq}, node, "--input-type=module", "-e", `
import assert from "node:assert/strict"
import { pathToFileURL } from "node:url"
const plugin = (await import(pathToFileURL(process.argv[1]))).default
let run
await plugin.setup({ location: { directory: process.cwd() }, tool: { hook: async (_, callback) => { run = command => callback({tool: "shell", input: {command}}) } } })
await run("git status --short")
await run("ls")
await assert.rejects(run("xcodebuild test"), /XcodeQueue hook error.*My account/)
await assert.rejects(run("git diff && swift test"), /XcodeQueue hook error.*My account/)
`, plugin)
		if result.code != 0 {
			t.Fatal(result)
		}
	}
}

func TestMigrateReleasedOpenCodeWithoutTerminalPath(t *testing.T) {
	const released = "ed4381979ed0006e46fc00745f95454a4b9e8b3e:integrations/"
	const oldPlugin = released + "opencode/xcodequeue.js"
	if exec.CommandContext(t.Context(), "git", "cat-file", "-e", oldPlugin).Run() != nil {
		t.Skip("the old OpenCode integration requires Git history containing ed43819")
	}
	old, err := exec.CommandContext(t.Context(), "git", "show", oldPlugin).Output()
	if err != nil {
		t.Fatal(err)
	}
	oldSkill, err := exec.CommandContext(t.Context(), "git", "show", released+"shared/SKILL.md").Output()
	if err != nil {
		t.Fatal(err)
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node is needed to exercise the installed OpenCode plugin")
	}
	f := newFixture(t)
	f.initQueue(f.repo)
	project := filepath.Join(f.task, ".opencode/plugins/xcodequeue.js")
	writeFile(t, project, string(old))
	skill := filepath.Join(f.task, ".opencode/skills/xcodequeue/SKILL.md")
	writeFile(t, skill, string(oldSkill))
	env := []string{"PATH=/usr/bin:/bin"}
	before := f.runBinary(f.task, env, node, "--input-type=module", "-e", `
import assert from "node:assert/strict"
import { pathToFileURL } from "node:url"
const plugin = (await import(pathToFileURL(process.argv[1]))).default
const hooks = await plugin.server({ directory: process.cwd() })
await assert.rejects(hooks["tool.execute.before"]({tool: "bash"}, {args: {command: "git status"}}), /cannot run xq/)
`, project)
	if before.code != 0 {
		t.Fatalf("expected the old plugin to fail without xq on PATH: %s", before)
	}

	var status install.AccountStatus
	read := f.ok(f.task, "agents", "--worktree", "--json")
	if err := json.Unmarshal([]byte(read.stdout), &status); err != nil {
		t.Fatal(err)
	}
	var token string
	for _, c := range status.Clients {
		if c.Target == "opencode" && c.Worktree != nil {
			token = c.Worktree.PreviewToken
		}
	}
	if token == "" {
		t.Fatalf("old plugin was not recognized: %s", read)
	}
	f.ok(f.task, "install", "--global", "opencode", "--migrate-worktree", token)
	backups, err := filepath.Glob(filepath.Join(f.home, ".local/share/xcodequeue/agents/backups/opencode-*/.opencode/plugins/xcodequeue.js"))
	if err != nil || len(backups) != 1 || readFile(t, backups[0]) != string(old) || exists(project) {
		t.Fatalf("old plugin was not backed up exactly once: %v, %v", backups, err)
	}
	backups, err = filepath.Glob(filepath.Join(f.home, ".local/share/xcodequeue/agents/backups/opencode-*/.opencode/skills/xcodequeue/SKILL.md"))
	if err != nil || len(backups) != 1 || readFile(t, backups[0]) != string(oldSkill) || exists(skill) {
		t.Fatalf("old skill was not backed up exactly once: %v, %v", backups, err)
	}
	f.env = append(f.env, env...)
	installed := readFile(t, filepath.Join(f.home, ".config/opencode/skills/xcodequeue/SKILL.md"))
	helper := filepath.Join(f.home, ".local/share/xcodequeue/agents/xq")
	help := f.runBinary(f.task, env, helper, "help", "recheck")
	if !strings.Contains(installed, "job.recheck_token") || !strings.Contains(installed, "retired_records_match") ||
		!strings.Contains(installed, "escaped_processes") || !strings.Contains(installed, ".xcfilelist") ||
		!strings.Contains(installed, "client_record_issue=after_exit") || !strings.Contains(installed, "`server_identity` or `base_identity`") ||
		!strings.Contains(installed, "exit 65 through a shell") || !strings.Contains(installed, "server_activity_unverified") ||
		!strings.Contains(installed, "at_recheck") || !strings.Contains(help.stdout, "at_recheck") ||
		!strings.Contains(installed, `--if-block "$TOKEN" --bazel-output-base "$BASE"`) ||
		!strings.Contains(installed, `--if-block "$TOKEN" --bazel-search-root "$CACHE"`) ||
		help.code != 0 || !strings.Contains(help.stdout, "--bazel-search-root") || !strings.Contains(help.stdout, "--bazel-output-base") || !strings.Contains(help.stdout, "exit 65") {
		t.Fatalf("expected the new skill and matching standalone helper: %s", help)
	}
	f.openCodePlugin(filepath.Join(f.home, ".config/opencode/plugins/xcodequeue.js"), []hookCase{
		{"git status", "git status", f.task, false},
		{"recheck", `"$HOME/.local/share/xcodequeue/agents/xq" -C "$DIR" recheck "$JOB" --if-block "$TOKEN"`, f.task, false},
		{"cache report", `"$HOME/.local/share/xcodequeue/agents/xq" -C "$DIR" doctor --bazel "$JOB" --bazel-search-root "$CACHE" --json`, f.task, false},
		{"cache recheck", `"$HOME/.local/share/xcodequeue/agents/xq" -C "$DIR" recheck "$JOB" --if-block "$TOKEN" --bazel-search-root "$CACHE"`, f.task, false},
		{"retired report", `"$HOME/.local/share/xcodequeue/agents/xq" -C "$DIR" doctor --bazel "$JOB" --bazel-output-base "$BASE" --json`, f.task, false},
		{"retired recheck", `"$HOME/.local/share/xcodequeue/agents/xq" -C "$DIR" recheck "$JOB" --if-block "$TOKEN" --bazel-output-base "$BASE"`, f.task, false},
		{"linked worktree", "xcodebuild test", f.task, true},
		{"main worktree", "xcodebuild build", f.repo, true},
		{"unregistered repo", "xcodebuild build", f.other, false},
	})
}

func TestRecheckSkillMigrationRecognizesOnlyShippedCopies(t *testing.T) {
	f := newFixture(t)
	f.ok(f.task, "install", "opencode")
	skill := filepath.Join(f.task, ".opencode/skills/xcodequeue/SKILL.md")
	if text := readFile(t, skill); !strings.Contains(text, "retired_records_match") || !strings.Contains(text, "exit 65") ||
		!strings.Contains(text, "client_record_issue=after_exit") || !strings.Contains(text, "`server_identity` or `base_identity`") {
		t.Fatal("worktree skill missing the retired-server or Xcode failure check")
	}
	for _, rev := range []string{"9cf4d1b", "e8fc5c2", "44492de", "3ac5a26", "90d505f", "fecfd94", "08d3427", "5e87a25", "c5c628d", "c80c697", "6841c41", "1b082ad"} {
		t.Run(rev, func(t *testing.T) {
			path := rev + ":integrations/shared/SKILL.md"
			if exec.CommandContext(t.Context(), "git", "cat-file", "-e", path).Run() != nil {
				t.Skipf("needs Git history containing %s", rev)
			}
			old, err := exec.CommandContext(t.Context(), "git", "show", path).Output()
			if err != nil {
				t.Fatal(err)
			}
			for _, edit := range []string{"", "\nLocal instructions\n"} {
				content := string(old) + edit
				writeFile(t, skill, content)
				var status install.AccountStatus
				if err := json.Unmarshal([]byte(f.ok(f.task, "agents", "--worktree", "--json").stdout), &status); err != nil {
					t.Fatal(err)
				}
				var token string
				for _, c := range status.Clients {
					if c.Target == "opencode" && c.Worktree != nil {
						token = c.Worktree.PreviewToken
					}
				}
				wantPreview := edit == ""
				if (token != "") != wantPreview || readFile(t, skill) != content {
					t.Fatalf("unexpected migration preview for %s (customized=%t)", rev, edit != "")
				}
			}
		})
	}
}
