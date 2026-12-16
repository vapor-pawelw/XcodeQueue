package e2e

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestAccountAgentsAcrossWorktrees(t *testing.T) {
	f := newFixture(t)
	settings := filepath.Join(f.home, ".claude", "settings.json")
	writeFile(t, settings, `{"permissions":{"allow":["Bash(ls)"]},"hooks":{"PreToolUse":[{"matcher":"Write","hooks":[{"type":"command","command":"echo mine"}]}]}}`+"\n")
	if err := os.Chmod(settings, 0600); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]string{{"--global"}, {"--global", "vim"}, {"all", "--global", "--global"}} {
		if got := f.run(f.task, append([]string{"install"}, bad...)...); got.code != 2 {
			t.Fatal(got)
		}
	}
	// The integration belongs to the account, even when installed outside Git.
	first := f.ok(f.root, "install", "--global", "all")
	if !strings.Contains(first.stdout, "Installed ~/") || strings.Contains(first.stdout, "repository instructions") {
		t.Fatal(first)
	}
	for _, dir := range []string{".agents", ".claude", ".config/opencode"} {
		skill := readFile(t, filepath.Join(f.home, dir, "skills/xcodequeue/SKILL.md"))
		for _, required := range []string{"route --json", "direct", "queue", "--snapshot", "worktree root", "wait", "agents/xq", "--title", "at most four words", "--description"} {
			if !strings.Contains(skill, required) {
				t.Errorf("missing account guidance for %s in %s", required, dir)
			}
		}
		if strings.Contains(skill, "--branch-label") {
			t.Errorf("account guidance still suggests a branch alias in %s", dir)
		}
	}
	for _, dir := range []string{f.repo, f.task, f.other, f.root} {
		if files := integrationFiles(t, dir); len(files) != 0 {
			t.Fatalf("global setup wrote to %s: %v", dir, files)
		}
	}
	if exists(filepath.Join(f.home, ".local/state/xcodequeue")) {
		t.Fatal("account install registered a queue")
	}
	for _, target := range []string{"codex", "opencode", "claude", "all"} {
		if again := f.ok(f.task, "install", target, "--global"); strings.Contains(again.stdout, "Installed ") || !strings.Contains(again.stdout, "Unchanged ~") {
			t.Fatalf("reinstall changed files: %s", again)
		}
	}
	if info, err := os.Stat(settings); err != nil || info.Mode().Perm() != 0600 || !strings.Contains(readFile(t, settings), "echo mine") || !strings.Contains(readFile(t, settings), "Bash(ls)") {
		t.Fatal("Claude's permissions or custom hooks changed")
	}
	claude := configuredHook(t, settings)
	codex := configuredHook(t, filepath.Join(f.home, ".codex/hooks.json"))
	f.initQueue(f.repo)
	later := filepath.Join(f.root, "new task")
	f.git(f.repo, "worktree", "add", "--detach", "-q", later)
	subdir := filepath.Join(later, "app")
	// The shared integration still works if no Terminal copy exists at all.
	saved := f.xq + ".away"
	if err := os.Rename(f.xq, saved); err != nil {
		t.Fatal(err)
	}
	f.xq = saved
	f.env = append(f.env, "XQ_BIN=/does/not/exist", "CLAUDE_PROJECT_DIR="+f.other)
	cases := []hookCase{
		{"main", "xcodebuild build", f.repo, true},
		{"linked", "xcodebuild test", f.task, true},
		{"created later", "xcodebuild -scheme 'Demo App' test", subdir, true},
		{"outside Git", "xcodebuild build", f.root, false},
		{"unregistered", "xcodebuild test", f.other, false},
		{"switch into registered", "cd '" + subdir + "' && xcodebuild build", f.other, true},
		{"switch away", "cd '" + f.other + "' && xcodebuild build", subdir, false},
		{"inventory", "xcodebuild -list", subdir, false},
		{"inspect chosen simulator", "simslim status ABC-123", subdir, false},
		{"chosen simulator", `xcodebuild test -destination "platform=iOS Simulator,id=$UDID"`, subdir, true},
		{"queued simulator", `"$HOME/.local/share/xcodequeue/agents/xq" run --title "Verify saved trips" -- xcodebuild test -destination "platform=iOS Simulator,id=$UDID"`, subdir, false},
		{"private helper", `"$HOME/.local/share/xcodequeue/agents/xq" -C "$DIR" route --json`, subdir, false},
		{"private helper and build", `~/.local/share/xcodequeue/agents/xq route && xcodebuild test`, subdir, true},
		{"queued", "xq -C '" + subdir + "' run -- xcodebuild test", f.other, false},
	}
	for _, cmd := range []string{codex, claude} {
		for _, c := range cases {
			code, out, diag := f.hookCommand(f.other, cmd, nil, map[string]any{
				"hook_event_name": "PreToolUse", "tool_name": "Bash", "cwd": c.cwd,
				"tool_input": map[string]string{"command": c.command},
			})
			assertVerdict(t, c.name, c.block, code, out, diag)
			if c.block {
				want := c.cwd
				if c.name == "switch into registered" {
					want = subdir
				}
				if !strings.Contains(out, want) || !strings.Contains(out, "agents/xq") {
					t.Errorf("denial lacks source directory or account helper: %s", out)
				}
			} else if out != "" || diag != "" {
				t.Errorf("the original permission flow must remain untouched for %s: %q %q", c.name, out, diag)
			}
		}
	}
	if _, err := exec.LookPath("node"); err == nil {
		f.openCodePlugin(filepath.Join(f.home, ".config/opencode/plugins/xcodequeue.js"), cases)
	}
	helper := filepath.Join(f.home, ".local/share/xcodequeue/agents/xq")
	if got := f.runBinary(f.other, nil, helper, "-C", subdir, "route"); got.code != 0 || got.stdout != "queue\n" {
		t.Fatal(got)
	}
	if len(f.status().Jobs) != 0 || f.git(f.repo, "status", "--porcelain") != "" || f.git(later, "status", "--porcelain") != "" {
		t.Fatal("classification submitted work or changed a checkout")
	}
}

func TestAccountHookRoutingFailure(t *testing.T) {
	f := newFixture(t)
	f.initQueue(f.repo)
	f.ok(f.task, "install", "--global", "codex")
	command := configuredHook(t, filepath.Join(f.home, ".codex/hooks.json"))
	registration := filepath.Join(f.stateDir, "registration.json")
	defer writeFile(t, registration, readFile(t, registration))
	writeFile(t, registration, "{")
	// Inspection of an unregistered repository must not depend on other
	// registrations. An unreadable managed project must not silently pass.
	for _, c := range []hookCase{{"broken", "xcodebuild build", f.task, true}, {"unrelated", "xcodebuild test", f.other, false}, {"ordinary", "git status", f.task, false}} {
		code, out, diag := f.hookCommand(f.repo, command, nil, map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Bash", "cwd": c.cwd, "tool_input": map[string]string{"command": c.command}})
		if code != 0 || diag != "" || !c.block && out != "" {
			t.Fatalf("%s: %d %q %q", c.name, code, out, diag)
		}
		if c.block {
			var v struct {
				Hook struct {
					Decision string `json:"permissionDecision"`
				} `json:"hookSpecificOutput"`
			}
			if json.Unmarshal([]byte(out), &v) != nil || v.Hook.Decision != "deny" || !strings.Contains(out, "route") {
				t.Fatalf("expected guidance to inspect the failed routing decision: %s", out)
			}
		}
	}
}
