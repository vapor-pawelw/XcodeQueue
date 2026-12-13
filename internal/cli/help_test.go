package cli

import (
	"bytes"
	"io"
	"slices"
	"strings"
	"testing"
)

func TestCommandHelpDoesNotTouchRepository(t *testing.T) {
	c := New(nil, nil, nil, nil)
	all := invoke(t.Context(), c, "", "--help")
	if all.code != 0 || all.stderr != "" || strings.Contains(all.stdout, "__worker") {
		t.Fatalf("global help: %+v", all)
	}
	for _, name := range []string{"init", "route", "run", "status", "logs", "wait", "cancel", "pause", "resume", "doctor", "recheck", "recover", "agents", "install", "clean", "version"} {
		if strings.Count(all.stdout, "  xq "+name+" ") == 0 {
			t.Errorf("%s is missing from help", name)
		}
		t.Run(name, func(t *testing.T) {
			var text string
			for _, args := range [][]string{{"help", name}, {name, "-h"}, {name, "--help"}} {
				got := invoke(t.Context(), c, "", args...)
				if got.code != 0 || got.stderr != "" || !strings.HasPrefix(got.stdout, "Usage: xq "+name) {
					t.Fatalf("%v: %+v", args, got)
				}
				if text != "" && text != got.stdout {
					t.Errorf("%v: inconsistent help", args)
				}
				text = got.stdout
			}
		})
	}
	for _, args := range [][]string{{"help", "unknown"}, {"unknown", "--help"}, {"help", "__worker"}} {
		got := invoke(t.Context(), c, "", args...)
		if got.code != 2 || got.stdout != "" || got.stderr == "" {
			t.Fatalf("%v: %+v", args, got)
		}
	}
}

func TestCommandHelpLeavesProgramArgumentsAlone(t *testing.T) {
	args := []string{"run", "--snapshot", "--", "swift", "help", "build", "--help", "-h"}
	if _, ok := WriteHelp(args, io.Discard, io.Discard); ok {
		t.Fatal("intercepted program flags")
	}
	cmd, err := parse(args)
	if err != nil || !slices.Equal(cmd.request.Argv, args[3:]) {
		t.Fatalf("argv: %v, %v", cmd.request.Argv, err)
	}
	// A reference or program called "help" is still an operand.
	if _, ok := WriteHelp([]string{"logs", "help"}, io.Discard, io.Discard); ok {
		t.Fatal("intercepted operand")
	}
	var errOut bytes.Buffer
	reader, writer := io.Pipe()
	reader.Close()
	defer writer.Close()
	if rc, ok := WriteHelp([]string{"logs", "--help"}, writer, &errOut); !ok || rc != 1 || errOut.Len() == 0 {
		t.Fatal("stdout failure not reported")
	}
}
