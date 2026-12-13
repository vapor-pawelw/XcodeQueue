package process

import (
	"context"
	"strings"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// Exit 65 alone is ambiguous. Use a bounded log tail only for a hint
// after process verification. Never turn build output into a command,
// a path to access, a change to the result or a reason to clear a slot.
func xcodeFileListDiagnostic(loc ports.LogLocation) *model.Diagnostic {
	tail, err := (Logs{MaxBytes: 64 << 10}).Tail(context.Background(), loc, 200)
	if err != nil {
		return nil
	}
	for line := range strings.SplitSeq(string(tail), "\n") {
		line = strings.TrimSpace(line)
		if (strings.HasPrefix(line, "error: Unable to load contents of file list:") ||
			strings.HasPrefix(line, "error: Unable to read contents of XCFileList ")) &&
			strings.Contains(line, ".xcfilelist") {
			return &model.Diagnostic{
				Code:    "xcode_file_list_unreadable",
				Message: "Xcode could not read a build phase file list (.xcfilelist).",
				Hint:    "Check the path in the build log against the builder checkout. If the project generates this list, run its generator in the same job before xcodebuild.",
			}
		}
	}
	return nil
}
