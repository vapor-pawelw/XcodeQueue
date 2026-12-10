package claude

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"xcodequeue/internal/model"
)

type fixture struct {
	Name       string `json:"name"`
	Command    string `json:"command"`
	Cwd        string `json:"cwd"`
	Expect     string `json:"expect"`
	Contains   string `json:"contains"`
	Diagnostic string `json:"diagnostic"`
}

type env struct {
	script, fakexq, repo, other, sentinel string
}

func setup(t *testing.T) env {
	t.Helper()
	dir := t.TempDir()
	fake := filepath.Join(dir, "xq")
	if out, err := exec.Command("go", "build", "-o", fake, "./testdata/fakexq").CombinedOutput(); err != nil {
		t.Fatalf("build fakexq: %v\n%s", err, out)
	}
	repo := filepath.Join(dir, "repo")
	other := filepath.Join(dir, "other")
	for _, d := range []string{filepath.Join(repo, "task"), other} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script, err := filepath.Abs("pre-command.sh")
	if err != nil {
		t.Fatal(err)
	}
	// Sentinel build tools prove the hook never executes the submitted text.
	bin := filepath.Join(dir, "bin")
	sentinel := filepath.Join(dir, "executed")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"xcodebuild", "bazel"} {
		body := "#!/bin/sh\necho " + tool + " >> " + sentinel + "\n"
		if err := os.WriteFile(filepath.Join(bin, tool), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return env{script, fake, repo, other, sentinel}
}

func (e env) run(t *testing.T, tool, event string, mutate func(*exec.Cmd)) (stdout, stderr string, code int) {
	t.Helper()
	cmd := exec.Command("/bin/sh", e.script)
	cmd.Stdin = strings.NewReader(event)
	cmd.Env = append(os.Environ(),
		"XQ_BIN="+e.fakexq, "FAKEXQ_WORKTREE="+e.repo, "XQ_CLAUDE_JSON_TOOL="+tool,
		"PATH="+filepath.Join(filepath.Dir(e.sentinel), "bin")+":"+os.Getenv("PATH"))
	if mutate != nil {
		mutate(cmd)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return out.String(), errb.String(), code
}

// event builds a PreToolUse Bash event in the shape documented for Claude Code 2.1.x.
func event(t *testing.T, tool, command, cwd string) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"session_id":      "s1",
		"transcript_path": "/tmp/t.jsonl",
		"cwd":             cwd,
		"permission_mode": "default",
		"hook_event_name": "PreToolUse",
		"tool_name":       tool,
		"tool_input":      map[string]any{"command": command, "description": "d", "timeout": 120000, "run_in_background": false},
		"tool_use_id":     "toolu_1",
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func eachTool(t *testing.T, f func(t *testing.T, tool string)) {
	for _, tool := range []string{"jq", "plutil"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Logf("skipping %s: not installed", tool)
			continue
		}
		t.Run(tool, func(t *testing.T) { f(t, tool) })
	}
}

func TestHookFixtures(t *testing.T) {
	e := setup(t)
	raw, err := os.ReadFile("testdata/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []fixture
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	sub := strings.NewReplacer("{repo}", e.repo, "{other}", e.other)
	eachTool(t, func(t *testing.T, tool string) {
		for _, c := range cases {
			t.Run(c.Name, func(t *testing.T) {
				out, stderr, code := e.run(t, tool, event(t, "Bash", sub.Replace(c.Command), sub.Replace(c.Cwd)), nil)
				if code != 0 {
					t.Fatalf("exit %d, stderr %q", code, stderr)
				}
				switch c.Expect {
				case "block":
					var r struct {
						Out struct {
							Name     string `json:"hookEventName"`
							Decision string `json:"permissionDecision"`
							Reason   string `json:"permissionDecisionReason"`
						} `json:"hookSpecificOutput"`
					}
					if err := json.Unmarshal([]byte(out), &r); err != nil {
						t.Fatalf("stdout %q: %v", out, err)
					}
					if r.Out.Name != "PreToolUse" || r.Out.Decision != "deny" || !strings.Contains(r.Out.Reason, c.Contains) {
						t.Fatalf("unexpected block %q", out)
					}
				case "pass":
					if c.Diagnostic == "" {
						if out != "" {
							t.Fatalf("expected no output, got %q", out)
						}
						break
					}
					var r map[string]any
					if err := json.Unmarshal([]byte(out), &r); err != nil {
						t.Fatalf("stdout %q: %v", out, err)
					}
					msg, _ := r["systemMessage"].(string)
					if len(r) != 1 || !strings.Contains(msg, c.Diagnostic) {
						t.Fatalf("expected systemMessage with %s, got %q", c.Diagnostic, out)
					}
				}
			})
		}
		if _, err := os.Stat(e.sentinel); err == nil {
			t.Fatal("hook executed a submitted build command")
		}
	})
}

func TestNonBashAndErrors(t *testing.T) {
	e := setup(t)
	eachTool(t, func(t *testing.T, tool string) {
		if out, _, code := e.run(t, tool, event(t, "Write", "xcodebuild test", e.repo), nil); code != 0 || out != "" {
			t.Fatalf("non-Bash tool: code %d out %q", code, out)
		}
		for name, in := range map[string]string{
			"malformed event": "{not json",
			"missing cwd":     `{"tool_name":"Bash","tool_input":{"command":"xcodebuild test"}}`,
			"relative cwd":    event(t, "Bash", "xcodebuild test", "relative/dir"),
		} {
			_, stderr, code := e.run(t, tool, in, nil)
			if code != 1 || !strings.Contains(stderr, "xcodequeue hook") {
				t.Errorf("%s: want exit 1 with diagnostic, got %d %q", name, code, stderr)
			}
		}
		_, stderr, code := e.run(t, tool, event(t, "Bash", "xcodebuild test", e.repo), func(c *exec.Cmd) {
			c.Env = append(c.Env, "XQ_BIN="+filepath.Join(e.other, "missing-xq"))
		})
		if code != 1 || !strings.Contains(stderr, "xq hook classify failed") {
			t.Errorf("missing xq: got %d %q", code, stderr)
		}
		if _, err := os.Stat(e.sentinel); err == nil {
			t.Fatal("hook executed a submitted build command")
		}
	})
}

func TestManifest(t *testing.T) {
	raw, err := os.ReadFile("manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var m model.InstallManifest
	if err := dec.Decode(&m); err != nil {
		t.Fatal(err)
	}
	if m.SchemaVersion != model.InstallManifestSchemaVersion || m.Target != model.InstallClaude {
		t.Fatalf("bad header: %+v", m)
	}
	if len(m.Files) != 1 || !m.Files[0].Executable || m.Files[0].Source != "integrations/claude/pre-command.sh" {
		t.Fatalf("bad files: %+v", m.Files)
	}
	info, err := os.Stat("pre-command.sh")
	if err != nil || info.Mode()&0o111 == 0 {
		t.Fatalf("hook script must be executable: %v", err)
	}
	if len(m.ConfigEdits) != 1 {
		t.Fatalf("want one config edit, got %d", len(m.ConfigEdits))
	}
	ce := m.ConfigEdits[0]
	if ce.Path != ".claude/settings.json" || ce.Format != model.ConfigJSON || ce.Action != model.ConfigAppend ||
		strings.Join(ce.Key, ".") != "hooks.PreToolUse" || strings.Join(ce.Match, ".") != "hooks.0.command" {
		t.Fatalf("bad config edit: %+v", ce)
	}
	var v struct {
		Matcher string `json:"matcher"`
		Hooks   []struct {
			Type    string `json:"type"`
			Command string `json:"command"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(ce.Value, &v); err != nil {
		t.Fatal(err)
	}
	if v.Matcher != "Bash" || len(v.Hooks) != 1 || v.Hooks[0].Type != "command" ||
		!strings.HasSuffix(v.Hooks[0].Command, m.Files[0].Destination) {
		t.Fatalf("hook entry does not run the installed script: %+v", v)
	}
}
