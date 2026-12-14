package install

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"syscall"
)

func lockInstallRoot(root *os.Root) (*os.File, error) {
	file, err := root.Open(".")
	if err != nil {
		return nil, fmt.Errorf("open directory for install lock: %w", err)
	}
	for {
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		file.Close()
		return nil, fmt.Errorf("lock directory for install: %w", err)
	}
	return file, nil
}

type destination struct {
	info    fs.FileInfo
	content []byte
}

type pathConflict struct {
	component string
	reason    string
}

func (e *pathConflict) Error() string {
	return fmt.Sprintf("%s %s", e.component, e.reason)
}

// Check each component so existing symlinks are preserved even when their
// targets are in the worktree. Root additionally confines each filesystem call.
func readDestination(root *os.Root, name string) (destination, error) {
	return readLimitedDestination(root, name, 0)
}

func readLimitedDestination(root *os.Root, name string, limit int64) (destination, error) {
	var component string
	for part := range strings.SplitSeq(name, "/") {
		component = path.Join(component, part)
		info, err := root.Lstat(component)
		if errors.Is(err, fs.ErrNotExist) {
			return destination{}, nil
		}
		if err != nil {
			return destination{}, err
		}
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			return destination{}, &pathConflict{component, "is a symbolic link"}
		case component != name && !info.IsDir():
			return destination{}, &pathConflict{component, "is not a directory"}
		case component == name:
			if !info.Mode().IsRegular() {
				return destination{}, &pathConflict{component, "is not a regular file"}
			}
			if limit > 0 && info.Size() > limit {
				return destination{}, &pathConflict{component, "is too large to inspect automatically"}
			}
			content, err := root.ReadFile(name)
			return destination{info, content}, err
		}
	}
	return destination{}, nil
}

func inspectDestination(root *os.Root, name string, report *Report) (destination, bool, error) {
	existing, err := readDestination(root, name)
	var conflict *pathConflict
	if errors.As(err, &conflict) {
		report.conflict(name, conflict.Error(),
			fmt.Sprintf("Review %s and provide a regular path at %s before rerunning.", conflict.component, name))
		return destination{}, false, nil
	}
	return existing, err == nil, err
}

func (r *Report) contentConflict(name, reason, resolution string) {
	if strings.HasSuffix(name, "/skills/xcodequeue/SKILL.md") {
		resolution = "Back up the edited XcodeQueue skill and keep custom rules in a separate skill outside the xcodequeue directory. " + resolution
	}
	r.conflict(name, reason, resolution)
}

func installFile(root *os.Root, name string, file filePlan, report *Report, user *account) error {
	existing, ready, err := inspectDestination(root, name, report)
	if !ready {
		return err
	}
	if user != nil {
		return user.installAsset(root, name, existing, file, report)
	}
	mode := fs.FileMode(0644)
	if file.executable {
		mode = 0755
	}
	if existing.info == nil {
		return recordWrite(root, name, existing, file.content, mode, report)
	}
	if !bytes.Equal(existing.content, file.content) {
		report.contentConflict(name, "existing file has different content",
			fmt.Sprintf("Move %s to a backup path, then rerun xq install to install the supplied asset.", name))
		return nil
	}
	currentMode := existing.info.Mode().Perm()
	if file.executable && currentMode&0100 == 0 {
		report.conflict(name, "existing asset is missing owner execute permission",
			fmt.Sprintf("Run chmod u+x on %s and rerun xq install.", name))
		return nil
	}
	if !file.executable && currentMode&0111 != 0 {
		report.conflict(name, "existing asset has execute permission",
			fmt.Sprintf("Run chmod a-x on %s and rerun xq install.", name))
		return nil
	}
	report.Unchanged = append(report.Unchanged, name)
	return nil
}

var errDestinationChanged = errors.New("destination changed during installation")

func recordWrite(root *os.Root, name string, before destination, content []byte, mode fs.FileMode, report *Report) error {
	if report.preview {
		report.Changed = append(report.Changed, name)
		return nil
	}
	err := writeDestination(root, name, before, content, mode)
	if errors.Is(err, errDestinationChanged) {
		report.conflict(name, err.Error(), "Review the latest contents and rerun xq install.")
		return nil
	}
	if err != nil {
		return err
	}
	report.Changed = append(report.Changed, name)
	return nil
}

func writeDestination(root *os.Root, name string, before destination, content []byte, mode fs.FileMode) error {
	dir := path.Dir(name)
	if err := root.MkdirAll(dir, 0755); err != nil {
		return err
	}

	tempName := path.Join(dir, ".xq-install-"+rand.Text())
	temp, err := root.OpenFile(tempName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	defer root.Remove(tempName)
	defer temp.Close()
	if n, err := temp.Write(content); err != nil {
		return err
	} else if n != len(content) {
		return io.ErrShortWrite
	}
	if before.info != nil {
		if err := temp.Chmod(before.info.Mode().Perm()); err != nil {
			return err
		}
	}
	if err := temp.Sync(); err != nil {
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}

	current, err := readDestination(root, name)
	var conflict *pathConflict
	if errors.As(err, &conflict) {
		return errDestinationChanged
	}
	if err != nil {
		return err
	}
	if before.info == nil {
		// Link publishes the finished file without replacing a concurrent creation.
		err := root.Link(tempName, name)
		if errors.Is(err, fs.ErrExist) {
			return errDestinationChanged
		}
		return err
	}
	if current.info == nil || !os.SameFile(before.info, current.info) ||
		before.info.Mode() != current.info.Mode() || !bytes.Equal(before.content, current.content) {
		return errDestinationChanged
	}
	return root.Rename(tempName, name)
}
