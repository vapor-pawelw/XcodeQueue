package worktreeid

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCaseFilesRejectAmbiguousSpellings(t *testing.T) {
	for _, tc := range []struct{ from, to []string }{
		{[]string{"logo"}, []string{"Logo", "LOGO"}},
		{[]string{"Logo", "LOGO"}, []string{"logo"}},
		{[]string{"logo"}, []string{"logo"}},
		{[]string{"logo"}, []string{"other"}},
	} {
		if got := PairCaseFiles(tc.from, tc.to); len(got) != 0 {
			t.Fatalf("paired %v -> %v as %v", tc.from, tc.to, got)
		}
	}
}

func TestCaseFilesRejectHardLinks(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "logo")
	if err := os.WriteFile(file, []byte("asset"), 0600); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, "Logo")
	if _, err := os.Lstat(other); err == nil {
		// On a case-insensitive volume both names already resolve.
		other = filepath.Join(dir, "extra-link")
	}
	if err := os.Link(file, other); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	info, err := root.Lstat("logo")
	if err != nil {
		t.Fatal(err)
	}
	pairs := PairCaseFiles([]string{"logo"}, []string{"Logo"})
	if pairs["logo"] != "Logo" {
		t.Fatalf("missing case-only candidate: %v", pairs)
	}
	if same, err := pairs.SameEntry(root, "logo", info); err != nil || same {
		t.Fatalf("accepted hard link: same=%v, error=%v", same, err)
	}
}
