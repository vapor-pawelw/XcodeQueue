package worktreeid

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"xcodequeue/internal/model"
)

// LinkedGitDir reads the current links without invoking Git. A Git process
// may have resolved .git before another worktree took its place.
func LinkedGitDir(root, commonDir string) (string, error) {
	admin, err := linkedPath(root, ".git", "gitdir: ")
	if err != nil {
		return "", err
	}
	common, err := linkedPath(admin, "commondir", "")
	if err != nil {
		return "", err
	}
	if common != commonDir || admin == common {
		return "", fmt.Errorf("worktree identity changed at %q: unexpected Git common directory %q", root, common)
	}
	return admin, VerifyBacklink(root, admin)
}

// VerifyLinked checks both directions of the link and the physical directories.
// It can run while maintenance already holds the checkout lock.
func VerifyLinked(b model.Builder) error {
	admin, err := LinkedGitDir(b.Path, b.GitCommonDir)
	if err != nil {
		return err
	}
	return Verify(b.Path, admin, b.GitCommonDir, b.Identity)
}

func linkedPath(dir, name, prefix string) (string, error) {
	path := filepath.Join(dir, name)
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	const limit = 1 << 20
	if !info.Mode().IsRegular() || info.Size() > limit {
		return "", fmt.Errorf("unexpected Git metadata at %q", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return "", err
	}
	target, ok := strings.CutPrefix(strings.TrimRight(string(data), "\r\n"), prefix)
	if !ok || target == "" || len(data) > limit {
		return "", fmt.Errorf("invalid Git metadata at %q", path)
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(dir, target)
	}
	return filepath.EvalSymlinks(target)
}
