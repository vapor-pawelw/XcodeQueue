// Package worktreeid binds builder ownership to a particular Git checkout.
package worktreeid

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"xcodequeue/internal/fileid"
	"xcodequeue/internal/model"
)

// Capture includes the common directory's file identity when commonDir is
// supplied. Pool slot records predate this field and use the registered path.
func Capture(root, gitDir, commonDir string, lock model.FileIdentity) (model.WorktreeIdentity, error) {
	rootID, err := directoryID(root)
	if err != nil {
		return model.WorktreeIdentity{}, err
	}
	adminID, err := directoryID(gitDir)
	if err != nil {
		return model.WorktreeIdentity{}, err
	}
	id := model.WorktreeIdentity{GitDir: gitDir, Admin: adminID, Root: rootID, Lock: lock}
	if commonDir != "" {
		id.Common, err = directoryID(commonDir)
	}
	return id, err
}

func Verify(root, gitDir, commonDir string, expected model.WorktreeIdentity) error {
	if expected.Common.Inode == 0 {
		commonDir = ""
	}
	actual, err := Capture(root, gitDir, commonDir, expected.Lock)
	if err != nil {
		return err
	}
	var changed string
	switch {
	case actual.GitDir != expected.GitDir:
		changed = fmt.Sprintf("expected Git metadata %q, found %q", expected.GitDir, gitDir)
	case actual.Root != expected.Root:
		changed = "the checkout root was replaced"
	case actual.Admin != expected.Admin:
		changed = "the Git metadata directory was replaced"
	case actual.Common != expected.Common:
		changed = "the Git common directory was replaced"
	default:
		return nil
	}
	return fmt.Errorf("worktree identity changed at %q (%s); return the registered worktree to this path", root, changed)
}

// OpenRoot checks the descriptor that will receive filesystem writes.
// Resolving Git objects or LFS pointers can outlast an earlier path check.
func OpenRoot(b model.Builder, gitDir string) (*os.Root, error) {
	if err := Verify(b.Path, gitDir, b.GitCommonDir, b.Identity); err != nil {
		return nil, err
	}
	if b.Mode == model.BuilderDedicated {
		if err := VerifyBacklink(b.Path, gitDir); err != nil {
			return nil, err
		}
	}
	root, err := os.OpenRoot(b.Path)
	if err != nil {
		return nil, err
	}
	info, err := root.Stat(".")
	if err == nil {
		var id model.FileIdentity
		id, err = fileid.Of(info)
		if err == nil && id != b.Identity.Root {
			err = fmt.Errorf("worktree identity changed while opening %q", b.Path)
		}
	}
	if err != nil {
		root.Close()
		return nil, err
	}
	return root, nil
}

// VerifyBacklink rejects a copied .git file that points to another linked
// worktree's branch and index. Main checkouts do not have a backlink.
func VerifyBacklink(root, gitDir string) error {
	backlink, err := os.ReadFile(filepath.Join(gitDir, "gitdir"))
	if err != nil {
		return err
	}
	dotGit := strings.TrimSuffix(string(backlink), "\n")
	if !filepath.IsAbs(dotGit) {
		dotGit = filepath.Join(gitDir, dotGit)
	}
	dotGit, err = filepath.EvalSymlinks(dotGit)
	if err != nil {
		return err
	}
	if dotGit != filepath.Join(root, ".git") {
		return fmt.Errorf("dedicated builder %q points to Git metadata for %q", root, dotGit)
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
