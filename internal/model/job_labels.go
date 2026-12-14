package model

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// JobLabels describes an admission for humans. None of these fields select
// a Git ref, change the invocation or participate in request-ID matching.
type JobLabels struct {
	Title       string `json:"title,omitempty"`
	BranchLabel string `json:"branch_label,omitempty"`
	Description string `json:"description,omitempty"`
}

func (l JobLabels) Validate() error {
	if l == (JobLabels{}) {
		return nil
	}
	for _, field := range []struct {
		name, value string
		max         int
	}{
		{"title", l.Title, 120},
		{"branch-label", l.BranchLabel, 80},
		{"description", l.Description, 320},
	} {
		v := field.value
		if v == "" {
			continue
		}
		if !utf8.ValidString(v) || strings.TrimSpace(v) == "" || strings.IndexFunc(v, invalidLabelRune) >= 0 {
			return fmt.Errorf("--%s requires one line of text without control characters", field.name)
		}
		if utf8.RuneCountInString(v) > field.max {
			return fmt.Errorf("--%s accepts at most %d characters", field.name, field.max)
		}
	}
	return nil
}

func invalidLabelRune(r rune) bool {
	return unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) || r == '\u2028' || r == '\u2029'
}
