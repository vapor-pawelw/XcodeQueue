package classifier

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestPreToolUseProtocol(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, body          string
		invalid, diagnostic bool
	}{
		{"empty", "", true, false},
		{"bad JSON", "{", true, false},
		{"trailing event", `{} {}`, true, false},
		{"missing cwd", `{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"ls"}}`, true, false},
		{"relative cwd", `{"hook_event_name":"PreToolUse","tool_name":"Bash","cwd":"task","tool_input":{"command":"ls"}}`, true, false},
		{"missing command", `{"hook_event_name":"PreToolUse","tool_name":"Bash","cwd":"/repo","tool_input":{}}`, true, false},
		{"other tool", `{"hook_event_name":"PreToolUse","tool_name":"Edit","tool_input":"different schema"}`, false, false},
		{"other event", `{"hook_event_name":"PostToolUse","tool_name":"Bash"}`, false, false},
		{"nonbuild", `{"hook_event_name":"PreToolUse","tool_name":"Bash","cwd":"/repo","tool_input":{"command":"git status","description":"files"},"extra":42}`, false, false},
		{"helper", `{"hook_event_name":"PreToolUse","tool_name":"Bash","cwd":"/repo","tool_input":{"command":"\"$HOME/.local/share/xcodequeue/agents/xq\" -C \"$DIR\" route --json"}}`, false, false},
		{"unknown wrapper", `{"hook_event_name":"PreToolUse","tool_name":"Bash","cwd":"/repo","tool_input":{"command":"$CUSTOM run"}}`, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var out bytes.Buffer
			err := RunPreToolUse(t.Context(), strings.NewReader(test.body), &out, func(_ context.Context, cwd string) (*Rules, error) {
				if !test.diagnostic || cwd != "/repo" {
					return nil, errors.New("unexpected repository lookup")
				}
				return &Rules{Worktree: cwd}, nil
			})
			if (err != nil) != test.invalid {
				t.Fatalf("error %v", err)
			}
			if test.diagnostic {
				var response map[string]string
				if json.Unmarshal(out.Bytes(), &response) != nil || len(response) != 1 || response["systemMessage"] == "" {
					t.Fatalf("expected a diagnostic without a permission override: %s", out.String())
				}
			} else if out.Len() != 0 {
				t.Fatalf("unexpected permission output: %s", out.String())
			}
		})
	}
}
