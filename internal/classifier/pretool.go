package classifier

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"

	"xcodequeue/internal/model"
)

// Codex CLI and Claude Code share the Bash PreToolUse wire format. Accept
// additional fields from the client, but use only the command and its actual
// working directory. The hook process itself may start in another project.
func RunPreToolUse(ctx context.Context, in io.Reader, out io.Writer, resolve Resolver) error {
	var event struct {
		Event string          `json:"hook_event_name"`
		Tool  string          `json:"tool_name"`
		Cwd   string          `json:"cwd"`
		Input json.RawMessage `json:"tool_input"`
	}
	decoder := json.NewDecoder(in)
	if err := decoder.Decode(&event); err != nil {
		return fmt.Errorf("decode PreToolUse event: %w", err)
	}
	if err := decoder.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return errors.New("expected exactly one PreToolUse event")
	}
	if event.Event != "PreToolUse" || event.Tool != "Bash" {
		return nil
	}
	var input struct {
		Command *string `json:"command"`
	}
	if err := json.Unmarshal(event.Input, &input); err != nil || input.Command == nil || !filepath.IsAbs(event.Cwd) {
		return errors.New("expected a Bash event with an absolute cwd and tool_input.command")
	}
	verdict, err := Classify(ctx, Request{SchemaVersion: SchemaVersion, Cwd: event.Cwd, Command: *input.Command}, resolve)
	var response struct {
		Hook    *permissionDecision `json:"hookSpecificOutput,omitempty"`
		Message string              `json:"systemMessage,omitempty"`
	}
	switch {
	case err != nil:
		response.Hook = deny("XcodeQueue could not verify the build directory. Check `xq -C DIR route` and the hook configuration before retrying. " + err.Error())
	case verdict.Decision == Block:
		response.Hook = deny(verdict.Message + " If xq is missing from PATH, use \"$HOME/" + model.AccountHelper + "\".")
	case verdict.Diagnostic != nil:
		response.Message = verdict.Diagnostic.Message
	default:
		// Silence lets the client make its normal permission decision.
		// Never issue an explicit allow or execute the requested command.
		return nil
	}
	return json.NewEncoder(out).Encode(response)
}

type permissionDecision struct {
	Event    string `json:"hookEventName"`
	Decision string `json:"permissionDecision"`
	Reason   string `json:"permissionDecisionReason"`
}

func deny(reason string) *permissionDecision {
	return &permissionDecision{Event: "PreToolUse", Decision: "deny", Reason: reason}
}
