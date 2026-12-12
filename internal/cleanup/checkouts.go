package cleanup

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"xcodequeue/internal/fileid"
	"xcodequeue/internal/model"
)

// Registration paths can stay the same when a repository or a linked
// checkout is replaced. Bind approval to the actual directories, including
// on older single-builder queues without a persisted worktree identity.
type checkoutBindings struct {
	Main, Common model.FileIdentity
	Builders     [model.PoolSize]model.WorktreeIdentity
}

func captureCheckouts(snapshot model.QueueSnapshot) (checkoutBindings, error) {
	var bindings checkoutBindings
	reg := snapshot.Registration
	var err error
	if reg.Repository.MainWorktree != "" { // A bare repository has no main checkout.
		bindings.Main, err = directoryIdentity(reg.Repository.MainWorktree)
		if err != nil {
			return bindings, err
		}
	}
	bindings.Common, err = directoryIdentity(reg.Repository.GitCommonDir)
	if err != nil {
		return bindings, err
	}
	if len(snapshot.Slots) > len(bindings.Builders) {
		return bindings, errors.New("unrecognized builder pool size")
	}
	for i := range snapshot.BuilderSlots() {
		id, err := captureCheckout(reg.PoolBuilder(i), len(snapshot.Slots) == 0)
		if err != nil {
			return bindings, fmt.Errorf("%s checkout: %w", model.SlotID(i), err)
		}
		if len(snapshot.Slots) != 0 && id != snapshot.Slots[i].Identity {
			return bindings, fmt.Errorf("%s checkout or lock changed. Inspect xq doctor", model.SlotID(i))
		}
		bindings.Builders[i] = id
	}
	return bindings, nil
}

func captureCheckout(builder model.Builder, single bool) (model.WorktreeIdentity, error) {
	var id model.WorktreeIdentity
	var err error
	id.Root, err = directoryIdentity(builder.Path)
	if err != nil {
		return id, err
	}
	id.GitDir, err = linkedGitDir(builder.Path)
	if err != nil {
		return id, err
	}
	id.Admin, err = directoryIdentity(id.GitDir)
	if err != nil {
		return id, err
	}
	lock, err := os.Lstat(builder.MutationLock)
	if single && builder.Identity.Lock.Inode == 0 && errors.Is(err, fs.ErrNotExist) {
		// Legacy single builders can have no lock. Cleanup never enrolls
		// a checkout or creates a missing lock during inspection.
		return id, nil
	}
	if err != nil {
		return id, err
	}
	if !lock.Mode().IsRegular() {
		return id, fmt.Errorf("expected a regular checkout lock at %q", builder.MutationLock)
	}
	id.Lock, err = fileid.Of(lock)
	return id, err
}

func directoryIdentity(path string) (model.FileIdentity, error) {
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		return model.FileIdentity{}, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return model.FileIdentity{}, err
	}
	if !info.IsDir() || canonical != path || !filepath.IsAbs(path) {
		return model.FileIdentity{}, fmt.Errorf("expected a canonical directory at %q", path)
	}
	return fileid.Of(info)
}

// The repository verifier checks Git membership and the backlink. Resolve
// the linked worktree's gitfile again for the physical approval fingerprint,
// including relative gitdir paths and Git's collision-suffixed admin names.
func linkedGitDir(path string) (string, error) {
	name := filepath.Join(path, ".git")
	file, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("expected a linked worktree gitfile at %q", name)
	}
	const limit = 1 << 20
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return "", err
	}
	dir, ok := strings.CutPrefix(strings.TrimRight(string(data), "\r\n"), "gitdir: ")
	if !ok || dir == "" || len(data) > limit {
		return "", fmt.Errorf("invalid linked worktree gitfile at %q", name)
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(path, dir)
	}
	return filepath.EvalSymlinks(dir)
}
