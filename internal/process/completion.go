package process

import (
	"context"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// A completion probe can account for a persistent process only after a
// recorded client exit. Unlike ToolCheck, it must identify every marked
// survivor itself. Only the original worker may wait for additional helpers.
// An opaque process must exit before any tool probe can clear the job.
type clientCompletion struct {
	spec   ports.ProcessSpec
	leader *model.ProcessIdentity
	tools  []string
	scan   scanResult
	onExit bool                 // false when inspecting a previously blocked job
	note   func(string, ...any) // only the original worker writes the job log
}

type completionProbe func(context.Context, clientCompletion) error

// Keep the same dispatch rules for initial supervision and later recovery.
// Only one adapter may explain the entire set of tools. Explicit ToolChecks
// keep their existing contract, including the veto on any marked survivor.
func (s *Supervisor) completionProbe(tools []string) (string, completionProbe) {
	if len(tools) == 0 || len(s.opts.ToolChecks) != 0 {
		return "", nil
	}
	for _, tool := range tools {
		switch tool {
		case "bazel", "bazelisk", "steve":
		default:
			return "", nil
		}
	}
	return "Bazel", s.checkBazel
}
