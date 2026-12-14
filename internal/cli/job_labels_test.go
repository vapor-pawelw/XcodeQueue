package cli

import (
	"slices"
	"strings"
	"testing"

	"xcodequeue/internal/model"
)

func TestRunOptionalJobLabels(t *testing.T) {
	argv := []string{"test", "--title", "actual flag", "--branch-label=f", "--description", "long"}
	c, err := parse(append([]string{"run", "--title=  Stan połączenia  ", "--branch-label", "Tryb offline",
		"--description", "Sprawdź po wznowieniu 🔄", "--snapshot", "--isolated", "--"}, argv...))
	want := model.JobLabels{Title: "Stan połączenia", BranchLabel: "Tryb offline", Description: "Sprawdź po wznowieniu 🔄"}
	if err != nil || c.request.Labels != want || !c.capture || !c.request.Isolated || !slices.Equal(c.request.Argv, argv) {
		t.Fatalf("labels should not change submission options or program arguments: %+v, %v", c, err)
	}
	for name, limit := range map[string]int{"--title": 120, "--branch-label": 80, "--description": 320} {
		if _, err := parse([]string{"run", name, strings.Repeat("ą", limit), "--", "test"}); err != nil {
			t.Fatal(err)
		}
		for _, invalid := range []string{"", " ", "line\nnext", "test\r", "x\t", "a\x1b[0m", "\u2028text", "\u2029", "\u202eabc", "\xff", strings.Repeat("ż", limit+1)} {
			if _, err := parse([]string{"run", name, invalid, "--", "test"}); err == nil {
				t.Errorf("accepted %s %q", name, invalid)
			}
		}
		for _, args := range [][]string{{"run", name, "again", name, "twice", "--", "test"}, {"run", name, "--", "test"}, {"status", name, "text"}} {
			if _, err := parse(args); err == nil {
				t.Errorf("accepted %q", args)
			}
		}
	}
}
