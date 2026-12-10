// Package classifier recognizes direct project commands in agent shell input.
package classifier

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
)

const SchemaVersion = 1

// Request is the JSON input for xq hook classify.
type Request struct {
	SchemaVersion int    `json:"schema_version"`
	Command       string `json:"command"`
	Cwd           string `json:"cwd"`
}

type Decision string

const (
	Pass  Decision = "pass"
	Block Decision = "block"
)

type Action string

const (
	Build    Action = "build"
	Test     Action = "test"
	Generate Action = "generate"
	Launch   Action = "launch"
)

type Match struct {
	Tool   string `json:"tool"`
	Action Action `json:"action"`
	Cwd    string `json:"cwd"`
}

type Diagnostic struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Verdict contains the first match and the first coverage diagnostic, if any.
type Verdict struct {
	SchemaVersion int         `json:"schema_version"`
	Decision      Decision    `json:"decision"`
	Match         *Match      `json:"match,omitempty"`
	Message       string      `json:"message,omitempty"`
	Diagnostic    *Diagnostic `json:"diagnostic,omitempty"`
}

// RunHook reads one request from stdin and writes one verdict to stdout. The
// executable maps an error to stderr and a nonzero exit status.
func RunHook(ctx context.Context, stdin io.Reader, stdout io.Writer, resolve Resolver) error {
	decoder := json.NewDecoder(stdin)
	decoder.DisallowUnknownFields()
	var input Request
	if err := decoder.Decode(&input); err != nil {
		return fmt.Errorf("decode hook request: %w", err)
	}
	if err := decoder.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return errors.New("expected exactly one hook request")
	}
	verdict, err := Classify(ctx, input, resolve)
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(verdict)
}

func Classify(ctx context.Context, input Request, resolve Resolver) (Verdict, error) {
	if input.SchemaVersion != SchemaVersion {
		return Verdict{}, fmt.Errorf("unsupported hook schema_version %d", input.SchemaVersion)
	}
	if !filepath.IsAbs(input.Cwd) || resolve == nil {
		return Verdict{}, errors.New("hook classification requires an absolute cwd and repository resolver")
	}
	return classify(ctx, input.Command, filepath.Clean(input.Cwd), resolve)
}
