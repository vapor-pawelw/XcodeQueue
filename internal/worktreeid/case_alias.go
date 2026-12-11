package worktreeid

import (
	"io/fs"
	"os"
	"path"
	"strings"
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
