// Package worktreeid binds pool ownership to a particular linked checkout.
package worktreeid

import (
	"fmt"
	"os"
	"path/filepath"

	"xcodequeue/internal/fileid"
	"xcodequeue/internal/model"
)

func Capture(root, gitDir string, lock model.FileIdentity) (model.WorktreeIdentity, error) {
	rootID, err := directoryID(root)
	if err != nil {
		return model.WorktreeIdentity{}, err
	}
	adminID, err := directoryID(gitDir)
	if err != nil {
		return model.WorktreeIdentity{}, err
	}
	return model.WorktreeIdentity{GitDir: gitDir, Admin: adminID, Root: rootID, Lock: lock}, nil
}

func Verify(root, gitDir string, expected model.WorktreeIdentity) error {
	actual, err := Capture(root, gitDir, expected.Lock)
	if err != nil {
		return err
	}
	if actual != expected {
		return fmt.Errorf("worktree identity changed at %q (expected Git metadata %q, found %q); return the registered worktree to this path", root, expected.GitDir, gitDir)
	}
	return nil
}

func directoryID(dir string) (model.FileIdentity, error) {
	canonical, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return model.FileIdentity{}, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return model.FileIdentity{}, err
	}
	if canonical != dir || !info.IsDir() {
		return model.FileIdentity{}, fmt.Errorf("%q must be a canonical directory", dir)
	}
	return fileid.Of(info)
}
