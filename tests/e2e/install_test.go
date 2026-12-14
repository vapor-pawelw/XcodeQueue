package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// integrationFiles snapshots the repo-local integration files with modes.
func integrationFiles(t *testing.T, worktree string) map[string]string {
	t.Helper()
	files := map[string]string{}
	for _, dir := range []string{".claude", ".codex", ".agents", ".opencode"} {
		root := filepath.Join(worktree, dir)
		if !exists(root) {
			continue
		}
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(worktree, path)
			files[rel] = fmt.Sprintf("%v %s", info.Mode(), readFile(t, path))
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return files
}

// hookCommand runs an installed hook command through the shell, as the
// client would, with a JSON event on stdin.
func (f *fixture) hookCommand(dir, command string, extraEnv []string, event any) (code int, stdout, stderr string) {
	f.t.Helper()
	input, err := json.Marshal(event)
	if err != nil {
		f.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	cmd := f.command(ctx, dir, extraEnv, "/bin/sh", "-c", command)
	var out, errOut bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(input), &out, &errOut
	err = cmd.Run()
	var exitErr *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exitErr) && ctx.Err() == nil:
		code = exitErr.ExitCode()
	default:
		f.t.Fatalf("hook %s: %v\n%s", command, err, errOut.String())
	}
	f.logf("hook %s in %s with %s: exit %d\nstdout:\n%s\nstderr:\n%s", command, dir, input, code, out.String(), errOut.String())
	return code, out.String(), errOut.String()
}

// configuredHook returns the single XcodeQueue command in a client's JSON hook config.
func configuredHook(t *testing.T, path string) string {
	t.Helper()
	var config struct {
		Hooks struct {
			PreToolUse []struct {
				Matcher string `json:"matcher"`
				Hooks   []struct {
					Command string `json:"command"`
				} `json:"hooks"`
			} `json:"PreToolUse"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(readFile(t, path)), &config); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	var found []string
	for _, entry := range config.Hooks.PreToolUse {
		for _, hook := range entry.Hooks {
			if strings.Contains(hook.Command, "xcodequeue") {
				found = append(found, hook.Command)
			}
		}
	}
	if len(found) != 1 {
		t.Fatalf("%s has %d XcodeQueue hooks: %q", path, len(found), found)
	}
	return found[0]
}

type hookCase struct {
	name    string
	command string
	cwd     string
	block   bool
}

// TestInstallerAndHooks installs all integrations before registration,
// reruns the installer, and drives each installed adapter through the real
// classifier in the built binary.
func TestInstallerAndHooks(t *testing.T) {
	f := newFixture(t)
	settings := filepath.Join(f.task, ".claude", "settings.json")
	writeFile(t, settings, `{"permissions":{"allow":["Bash(ls)"]},"hooks":{"PreToolUse":[{"matcher":"Write","hooks":[{"type":"command","command":"echo user-hook"}]}]}}`+"\n")

	first := f.ok(f.task, "install", "all")
	if !strings.Contains(first.stdout, "Installed ") {
		t.Fatalf("first install:\n%s", first)
	}
	installed := integrationFiles(t, f.task)
	for _, want := range []string{
		".claude/skills/xcodequeue/SKILL.md", ".claude/hooks/xcodequeue-pre-command.sh", ".claude/settings.json",
		".agents/skills/xcodequeue/SKILL.md", ".codex/hooks/xcodequeue-pre-command.py", ".codex/hooks.json",
		".opencode/skills/xcodequeue/SKILL.md", ".opencode/plugins/xcodequeue.js",
	} {
		if _, ok := installed[want]; !ok {
			t.Errorf("install all did not create %s; have %v", want, installed)
		}
	}
	if info, err := os.Stat(filepath.Join(f.task, ".claude", "hooks", "xcodequeue-pre-command.sh")); err != nil || info.Mode().Perm()&0o100 == 0 {
		t.Errorf("Claude hook is not executable: %v %v", info, err)
	}
	for _, global := range []string{".claude", ".codex", ".agents", ".opencode", ".config"} {
		if exists(filepath.Join(f.home, global)) {
			t.Errorf("installer wrote global config at %s", filepath.Join(f.home, global))
		}
	}

	// Reruns change nothing and do not duplicate the hook entries.
	for _, target := range []string{"all", "claude", "codex", "opencode"} {
		again := f.ok(f.task, "install", target)
		if strings.Contains(again.stdout, "Installed ") || !strings.Contains(again.stdout, "Unchanged ") {
			t.Errorf("rerun install %s reported changes:\n%s", target, again)
		}
	}
	if got := integrationFiles(t, f.task); fmt.Sprint(got) != fmt.Sprint(installed) {
		t.Errorf("rerun changed integration files")
	}
	var claudeConfig struct {
		Permissions struct {
			Allow []string `json:"allow"`
		} `json:"permissions"`
		Hooks struct {
			PreToolUse []struct {
				Matcher string `json:"matcher"`
			} `json:"PreToolUse"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(readFile(t, settings)), &claudeConfig); err != nil {
		t.Fatal(err)
	}
	if len(claudeConfig.Permissions.Allow) != 1 || len(claudeConfig.Hooks.PreToolUse) != 2 || claudeConfig.Hooks.PreToolUse[0].Matcher != "Write" {
		t.Errorf("user Claude settings not preserved: %s", readFile(t, settings))
	}
	if r := f.run(f.task, "install", "vim"); r.code != 2 {
		t.Errorf("unknown install target:\n%s", r)
	}

	claude := configuredHook(t, settings)
	codex := configuredHook(t, filepath.Join(f.task, ".codex", "hooks.json"))
	claudeEnv := []string{"CLAUDE_PROJECT_DIR=" + f.task}
	claudeHook := func(c hookCase) {
		t.Helper()
		code, stdout, stderr := f.hookCommand(f.task, claude, claudeEnv, map[string]any{
			"hook_event_name": "PreToolUse", "tool_name": "Bash", "cwd": c.cwd,
			"tool_input": map[string]any{"command": c.command},
		})
		assertVerdict(t, "claude "+c.name, c.block, code, stdout, stderr)
	}
	codexHook := func(c hookCase) {
		t.Helper()
		code, stdout, stderr := f.hookCommand(f.task, codex, nil, map[string]any{
			"hook_event_name": "PreToolUse", "tool_name": "Bash", "cwd": c.cwd,
			"tool_input": map[string]any{"command": c.command},
		})
		assertVerdict(t, "codex "+c.name, c.block, code, stdout, stderr)
	}

	build := "xcodebuild -scheme 'Demo App' test"
	// Before registration the repository is out of scope.
	claudeHook(hookCase{"unregistered build", build, f.task, false})

	f.initQueue(f.task)
	cases := []hookCase{
		{"build in task subdirectory", build, filepath.Join(f.task, "app"), true},
		{"build in main worktree", "xcodebuild build", f.repo, true},
		{"read-only command", "git status", f.task, false},
		{"queued command", "xq run -- xcodebuild -scheme 'Demo App' test", f.task, false},
		{"named job", "xq run --title 'Check cart' --branch-label 'Saved cart recovery' --description 'Verify after reconnect.' -- xcodebuild test", f.task, false},
		{"queued snapshot", "xq run --snapshot --include 'app/Local Fixture.json' -- xcodebuild test", f.task, false},
		{"unrelated repository", build, f.other, false},
	}
	_, codexErr := exec.LookPath("python3")
	for _, c := range cases {
		claudeHook(c)
		if codexErr == nil {
			codexHook(c)
		}
	}
	// The Claude adapter falls back to macOS plutil without jq.
	plutilEnv := append(slices.Clone(claudeEnv), "XQ_CLAUDE_JSON_TOOL=plutil")
	for _, c := range []hookCase{cases[0], cases[2]} {
		code, stdout, stderr := f.hookCommand(f.task, claude, plutilEnv, map[string]any{
			"hook_event_name": "PreToolUse", "tool_name": "Bash", "cwd": c.cwd,
			"tool_input": map[string]any{"command": c.command},
		})
		assertVerdict(t, "claude plutil "+c.name, c.block, code, stdout, stderr)
	}
	if codexErr != nil {
		t.Log("python3 not found; skipped the installed Codex adapter")
	}

	if _, err := exec.LookPath("node"); err != nil {
		t.Log("node not found; skipped the installed OpenCode plugin")
	} else {
		f.openCodePlugin(filepath.Join(f.task, ".opencode", "plugins", "xcodequeue.js"), cases)
	}

	// No hook decision submitted or changed queue work.
	if q := f.status(); len(q.Jobs) != 0 {
		t.Fatalf("hooks created jobs: %+v", q.Jobs)
	}
}

func assertVerdict(t *testing.T, name string, block bool, code int, stdout, stderr string) {
	t.Helper()
	if code != 0 {
		t.Errorf("%s: hook exit %d\nstdout: %s\nstderr: %s", name, code, stdout, stderr)
		return
	}
	if !block {
		if strings.Contains(stdout, "deny") {
			t.Errorf("%s: expected pass, got %s", name, stdout)
		}
		return
	}
	var response struct {
		HookSpecificOutput struct {
			HookEventName            string `json:"hookEventName"`
			PermissionDecision       string `json:"permissionDecision"`
			PermissionDecisionReason string `json:"permissionDecisionReason"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(stdout), &response); err != nil {
		t.Errorf("%s: decode hook response %q: %v", name, stdout, err)
		return
	}
	h := response.HookSpecificOutput
	if h.HookEventName != "PreToolUse" || h.PermissionDecision != "deny" || !hasSourceGuidance(h.PermissionDecisionReason) {
		t.Errorf("%s: expected a deny with HEAD and snapshot guidance, got %s", name, stdout)
	}
}

func hasSourceGuidance(message string) bool {
	return strings.Contains(message, "xq run -- PROGRAM ARG...") &&
		strings.Contains(message, "local HEAD") &&
		strings.Contains(message, "xq run --snapshot -- PROGRAM ARG...") &&
		strings.Contains(message, "--include PATH") &&
		strings.Contains(message, "relative to the worktree root")
}

// openCodePlugin imports the installed plugin with node and drives its V1
// tool.execute.before hook against the real classifier.
func (f *fixture) openCodePlugin(plugin string, cases []hookCase) {
	t := f.t
	t.Helper()
	script := filepath.Join(f.root, "opencode-check.mjs")
	writeFile(t, script, `
import { pathToFileURL } from "node:url"
const [pluginPath, directory, casesJSON] = process.argv.slice(2)
const plugin = (await import(pathToFileURL(pluginPath))).default
const hooks = await plugin.server({ directory, client: { app: { log: async () => {} } } })
const results = []
for (const c of JSON.parse(casesJSON)) {
  try {
    await hooks["tool.execute.before"]({ tool: "bash", sessionID: "s", callID: c.name }, { args: { command: c.command, workdir: c.cwd } })
    results.push({ name: c.name, blocked: false, message: "" })
  } catch (error) {
    results.push({ name: c.name, blocked: true, message: String(error.message) })
  }
}
console.log(JSON.stringify(results))
`)
	casesJSON, _ := json.Marshal(func() []map[string]string {
		var out []map[string]string
		for _, c := range cases {
			out = append(out, map[string]string{"name": c.name, "command": c.command, "cwd": c.cwd})
		}
		return out
	}())
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	cmd := f.command(ctx, f.task, nil, "node", script, plugin, f.task, string(casesJSON))
	out, err := cmd.Output()
	f.logf("opencode plugin: %s %v", out, err)
	if err != nil {
		var stderr []byte
		if e, ok := err.(*exec.ExitError); ok {
			stderr = e.Stderr
		}
		t.Fatalf("opencode plugin check: %v\n%s\n%s", err, out, stderr)
	}
	var results []struct {
		Name    string `json:"name"`
		Blocked bool   `json:"blocked"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(out, &results); err != nil || len(results) != len(cases) {
		t.Fatalf("opencode results %s: %v", out, err)
	}
	for i, c := range cases {
		r := results[i]
		if c.block && strings.HasPrefix(plugin, f.home+"/") && !strings.Contains(r.Message, "agents/xq") {
			t.Errorf("OpenCode account hook did not identify its private xq: %s", r.Message)
		}
		if r.Blocked != c.block || (c.block && !hasSourceGuidance(r.Message)) || strings.Contains(r.Message, "hook error") {
			t.Errorf("opencode %s: blocked=%v message=%q, want blocked=%v", c.name, r.Blocked, r.Message, c.block)
		}
	}
}
