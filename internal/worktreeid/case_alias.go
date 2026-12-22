package worktreeid

import (
	"io/fs"
	"os"
	"path"
	"strings"
	"syscall"
)

// CaseAlias returns the on-disk spelling when name resolves to the same entry
// under a different casing. An actual entry at name takes precedence.
func CaseAlias(root *os.Root, name string, info os.FileInfo) (string, error) {
	actual := "."
	for component := range strings.SplitSeq(name, "/") {
		children, err := fs.ReadDir(root.FS(), actual)
		if err != nil {
			return "", err
		}
		var spelling string
		for _, child := range children {
			if child.Name() == component {
				spelling = component
				break
			}
			if strings.EqualFold(child.Name(), component) {
				spelling = child.Name()
			}
		}
		if spelling == "" {
			return "", nil
		}
		actual = path.Join(actual, spelling)
	}
	if actual == name {
		return "", nil
	}
	resolved, err := root.Lstat(actual)
	if err != nil || !os.SameFile(info, resolved) {
		return "", err
	}
	return actual, nil
}

// CaseFiles maps each unique candidate to its spelling in the other tree.
// Git can retain a directory's original spelling on disk during a switch
// when a generated sibling prevents removing that directory.
type CaseFiles map[string]string

// PairCaseFiles indexes candidates only. Call SameEntry before accepting a
// collision. A file can be a candidate in either direction of a checkout.
func PairCaseFiles(names, candidates []string) CaseFiles {
	pairs := make(CaseFiles)
	if len(names) == 0 || len(candidates) == 0 {
		return pairs
	}
	type pair struct {
		name, other string
		ambiguous   bool
	}
	byKey := make(map[string]pair, len(names))
	for _, name := range names {
		key := strings.ToLower(name)
		_, duplicate := byKey[key]
		byKey[key] = pair{name: name, ambiguous: duplicate}
	}
	for _, other := range candidates {
		key := strings.ToLower(other)
		p, ok := byKey[key]
		if !ok {
			continue
		}
		p.ambiguous = p.ambiguous || p.other != ""
		p.other = other
		byKey[key] = p
	}
	for _, p := range byKey {
		if !p.ambiguous && p.name != p.other && strings.EqualFold(p.name, p.other) {
			pairs[p.name] = p.other
		}
	}
	return pairs
}

// SameEntry checks both spellings against the filesystem. Hard links can
// give distinct entries identical file IDs, so require a single link.
func (pairs CaseFiles) SameEntry(root *os.Root, name string, info os.FileInfo) (bool, error) {
	other, found := pairs[name]
	if !found || !info.Mode().IsRegular() {
		return false, nil
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || stat.Nlink != 1 {
		return false, nil
	}
	original, err := root.Lstat(other)
	if err != nil {
		return false, err
	}
	return os.SameFile(info, original), nil
}
