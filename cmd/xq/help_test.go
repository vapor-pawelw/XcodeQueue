package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestHelpDoesNotRequireGitOrWorker(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HOME", "")
	t.Setenv("PATH", "")
	t.Setenv("XQ_JOB_ID", "running")
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"--help"}, "xq help COMMAND"},
		{[]string{"run", "--help"}, "--snapshot"},
		{[]string{"help", "logs"}, "--follow"},
		{[]string{"install", "help"}, "opencode"},
		{[]string{"help", "clean"}, "--if-preview"},
		{[]string{"init", "-h"}, "--if-unregistered"},
		{[]string{"status", "--help"}, "--history-limit"},
		{[]string{"cancel", "-h"}, "--if-queued"},
		{[]string{"help", "cancel"}, "control_token"},
		{[]string{"help", "pause"}, "--if-job"},
		{[]string{"pause", "--help"}, "--if-active"},
	} {
		var out, diag bytes.Buffer
		rc := run(t.Context(), tt.args, nil, &out, &diag)
		if rc != 0 || diag.Len() != 0 || !strings.Contains(out.String(), tt.want) {
			t.Errorf("%v returned %d, stdout %q, stderr %q", tt.args, rc, &out, &diag)
		}
	}
}
