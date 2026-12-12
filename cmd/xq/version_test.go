package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestSourceVersion(t *testing.T) {
	const commit = "0123456789abcdef0123456789abcdef01234567"
	const timestamp = "2026-03-05T00:01:02+01:00"
	for _, tt := range []struct{ revision, stamp, want string }{
		{commit, timestamp, "2026.3.4 (0123456789ab)"},
		{commit, "", "dev (0123456789ab)"},
		{"", "", "dev"},
		{"abcd", timestamp, "dev"},
		{"/private/path/to/a/repository", timestamp, "dev"},
	} {
		if got := sourceVersion(tt.revision, tt.stamp); got != tt.want {
			t.Errorf("sourceVersion(%q, %q) = %q, want %q", tt.revision, tt.stamp, got, tt.want)
		}
	}
}

func TestVersionBeforeRepositorySetup(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HOME", "")
	t.Setenv("PATH", "")
	previous := sourceStamp
	t.Cleanup(func() { sourceStamp = previous })
	sourceStamp = "0123456789abcdef0123456789abcdef01234567@2026-03-05T00:01:02+01:00"
	for _, command := range []string{"version", "--version"} {
		var out, diag bytes.Buffer
		code := run(t.Context(), []string{command}, nil, &out, &diag)
		if code != 0 || out.String() != "xq 2026.3.4 (0123456789ab)\n" || diag.Len() != 0 {
			t.Errorf("%s returned %d, stdout %q, stderr %q", command, code, &out, &diag)
		}
		out.Reset()
		diag.Reset()
		code = run(t.Context(), []string{command, "extra"}, nil, &out, &diag)
		if code != 2 || out.Len() != 0 || !strings.Contains(diag.String(), "Usage:") {
			t.Errorf("%s extra returned %d, stdout %q, stderr %q", command, code, &out, &diag)
		}
	}
}
