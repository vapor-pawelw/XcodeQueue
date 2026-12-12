package model

import (
	"encoding/json"
	"fmt"
	"unicode/utf8"
)

// AssetMessagePreview shortens an oversized error at a UTF-8 boundary. Older
// workers sometimes combined all per-path errors in a single message.
func AssetMessagePreview(message string, limit int) string {
	if len(message) <= limit {
		return message
	}
	for limit > 0 && !utf8.RuneStart(message[limit]) {
		limit--
	}
	return fmt.Sprintf("%s… (message shortened from %d bytes).", message[:limit], len(message))
}

// AssetDiagnosticPreview returns a prefix of complete records and a notice
// when some were omitted. The worker bounds new failures before persistence.
// Queue status uses the same limits for old jobs without altering their data.
func AssetDiagnosticPreview(all []AssetDiagnostic) ([]AssetDiagnostic, string) {
	const maxRecords, maxBytes = 16, 8 << 10
	sample := all[:min(len(all), maxRecords)]
	remaining := maxBytes - 2 // JSON array brackets.
	for i, a := range sample {
		if i != 0 {
			remaining-- // Comma.
		}
		// Avoid marshaling a single enormous record just to measure it.
		if len(a.Path)+len(a.ObjectID)+len(a.Code)+len(a.Message)+len(a.Hint) > remaining {
			sample = sample[:i]
			break
		}
		// Paths with quotes or control characters expand during encoding.
		data, err := json.Marshal(a)
		if err != nil || len(data) > remaining {
			sample = sample[:i]
			break
		}
		remaining -= len(data)
	}
	if len(sample) == len(all) {
		return sample, ""
	}
	notice := fmt.Sprintf("Showing %d of %d LFS asset diagnostics.", len(sample), len(all))
	if len(sample) == 0 {
		// Never present a shortened path or object ID as a structured record.
		notice += fmt.Sprintf(" First path begins with %.160q.", all[0].Path)
	}
	return sample, notice
}
