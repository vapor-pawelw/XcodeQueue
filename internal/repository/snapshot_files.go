package repository

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"syscall"

	"xcodequeue/internal/assets"
	"xcodequeue/internal/model"
)

type snapshotCapture struct {
	root      *os.Root
	oidLength int
}

type snapshotObservation struct {
	entry   snapshotEntry
	payload assets.PointerIdentity
	hasLF   bool
	hasCRLF bool
}

func (c snapshotCapture) capturePath(ctx context.Context, name string, rule snapshotRule, base, index snapshotEntry,
	pointer assets.PointerIdentity) (snapshotEntry, snapshotEntry, error) {
	observation, err := c.observe(ctx, name, pointer.ObjectID != "", rule.normalize)
	observed := observation.entry
	if err != nil || observed.mode == "" {
		return snapshotEntry{}, observed, err
	}

	captured := observed
	switch {
	case observed.mode == "120000":
		if rule.noSymlinks {
			return captured, observed, errors.New("builder Git configuration disables symbolic links")
		}
		if pointer.ObjectID != "" || rule.lfs {
			return captured, observed, unsupportedLFS()
		}
	case rule.unsupported != "":
		return captured, observed, fmt.Errorf("Git attribute %s can transform the captured bytes; commit the source and use xq run without --snapshot", rule.unsupported)
	case pointer.ObjectID != "":
		if rule.toCRLF || (observed.oid != base.oid && observation.payload != pointer) {
			return captured, observed, unsupportedLFS()
		}
		// The runner materializes this same payload through the existing LFS
		// preflight. Never store hydrated LFS files as ordinary Git blobs.
		captured.oid = base.oid
		return captured, observed, nil
	case rule.lfs:
		return captured, observed, unsupportedLFS()
	case observation.hasCRLF || (rule.toCRLF && observation.hasLF):
		return captured, observed, errors.New("Git line-ending conversion would change the bytes; commit the source and use xq run without --snapshot")
	}

	return captured, observed, c.store(ctx, name, captured, base, index)
}

func unsupportedLFS() error {
	return errors.New("cannot snapshot new or changed Git LFS content; commit it and use xq run without --snapshot")
}

func (c snapshotCapture) verify(ctx context.Context, name string, indexed snapshotEntry) (snapshotEntry, error) {
	if indexed.mode == "160000" {
		return indexed, c.checkSubmodule(name)
	}
	entry, err := c.observe(ctx, name, false, false)
	return entry.entry, err
}

func (c snapshotCapture) observe(ctx context.Context, name string, hashPayload, lineEndings bool) (snapshotObservation, error) {
	var result snapshotObservation
	err := c.read(ctx, name, func(mode string, size int64, source io.Reader) error {
		var blob hash.Hash = sha1.New()
		if c.oidLength == 64 {
			blob = sha256.New()
		}
		fmt.Fprintf(blob, "blob %d\x00", size)
		payload := sha256.New()
		var lines snapshotLines
		w := io.Writer(blob)
		if hashPayload {
			w = io.MultiWriter(w, payload)
		}
		if lineEndings {
			w = io.MultiWriter(w, &lines)
		}
		n, err := io.Copy(w, source)
		if err != nil {
			return err
		}
		if n != size {
			return errSourceChanged
		}
		result.entry = snapshotEntry{mode: mode, oid: hex.EncodeToString(blob.Sum(nil))}
		if hashPayload {
			result.payload = assets.PointerIdentity{ObjectID: hex.EncodeToString(payload.Sum(nil)), Size: size}
		}
		result.hasLF, result.hasCRLF = lines.hasLF, lines.hasCRLF
		return nil
	})
	return result, err
}

type snapshotLines struct {
	hasLF, hasCRLF, prevCR bool
}

func (line *snapshotLines) Write(data []byte) (int, error) {
	if len(data) != 0 {
		line.hasLF = line.hasLF || bytes.ContainsRune(data, '\n')
		line.hasCRLF = line.hasCRLF || (line.prevCR && data[0] == '\n') || bytes.Contains(data, []byte("\r\n"))
		line.prevCR = data[len(data)-1] == '\r'
	}
	return len(data), nil
}

func (c snapshotCapture) store(ctx context.Context, name string, entry, base, indexed snapshotEntry) error {
	if entry.mode == "" || entry.oid == base.oid || entry.oid == indexed.oid {
		return nil
	}
	stored := false
	err := c.read(ctx, name, func(mode string, _ int64, input io.Reader) error {
		if mode != entry.mode {
			return errSourceChanged
		}
		out, err := snapshotGit(ctx, c.root.Name(), "", input, "hash-object", "--no-filters", "-w", "--stdin")
		if err == nil && gitLine(out) != entry.oid {
			return errSourceChanged
		}
		stored = err == nil
		return err
	})
	if err == nil && !stored {
		return fmt.Errorf("%w: %q disappeared", errSourceChanged, name)
	}
	return err
}

// checkParents treats children of a replaced directory as deleted. It also
// keeps nested checkout contents out of the parent repository's snapshot.
func (c snapshotCapture) checkParents(name string) error {
	dir := ""
	for component := range strings.SplitSeq(path.Dir(name), "/") {
		if component == "." {
			break
		}
		dir = path.Join(dir, component)
		info, err := c.root.Lstat(dir)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return os.ErrNotExist
		}
		_, err = c.root.Lstat(dir + "/.git")
		switch {
		case err == nil:
			return fmt.Errorf("path is within nested checkout %q", dir)
		case !errors.Is(err, os.ErrNotExist):
			return err
		}
	}
	return nil
}

func (c snapshotCapture) read(ctx context.Context, name string, consume func(string, int64, io.Reader) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := c.checkParents(name); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	info, err := c.root.Lstat(name)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return err
	case info.IsDir():
		// Git records deletion of a file replaced by a directory. Only
		// independently tracked or explicitly included children are read.
		return nil
	case info.Mode()&os.ModeSymlink != 0:
		target, err := c.root.Readlink(name)
		if err != nil {
			return err
		}
		return consume("120000", int64(len(target)), strings.NewReader(target))
	case !info.Mode().IsRegular():
		return errors.New("expected a regular file or symlink")
	}

	file, err := c.root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return err
	}
	if !sameSnapshotFile(info, opened) {
		return errSourceChanged
	}
	mode := "100644"
	if opened.Mode()&0o100 != 0 {
		mode = "100755"
	}
	// Bound a read even if another process keeps appending to the file.
	reader := snapshotReader{ctx, io.LimitReader(file, opened.Size()+1)}
	if err := consume(mode, opened.Size(), reader); err != nil {
		return err
	}
	after, err := c.root.Lstat(name)
	if err != nil {
		return err
	}
	if !sameSnapshotFile(opened, after) {
		return errSourceChanged
	}
	return nil
}

func sameSnapshotFile(before, after os.FileInfo) bool {
	return os.SameFile(before, after) && before.Size() == after.Size() &&
		before.Mode() == after.Mode() && before.ModTime().Equal(after.ModTime())
}

type snapshotReader struct {
	ctx context.Context
	io.Reader
}

func (r snapshotReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

func (c snapshotCapture) checkSubmodule(name string) error {
	if err := c.checkParents(name); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	dir, err := c.root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect submodule %q: %w", name, err)
	}
	defer dir.Close()
	_, err = dir.Readdirnames(1)
	if err == io.EOF {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("cannot snapshot populated submodule %q; the builder does not check out submodule contents", name)
}

// VerifySnapshotFiles checks worktree bytes and Git modes without invoking
// clean filters. Nil names selects the entire tree. A non-nil list selects
// existing entries from that tree, for checking a checkout transition.
// Required LFS payloads are verified against their pointer identity. Other
// paths, including unselected LFS pointers, must match the Git bytes.
func VerifySnapshotFiles(ctx context.Context, worktree, commit string, names []string, payloads map[string]model.LFSPayload) error {
	entries, err := headEntries(ctx, worktree, commit)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(worktree)
	if err != nil {
		return err
	}
	defer root.Close()
	capture := snapshotCapture{root: root, oidLength: len(commit)}
	// Read potentially large payloads first, then verify ordinary source
	// files as close to launch as possible.
	for _, name := range slices.Sorted(maps.Keys(payloads)) {
		if err := capture.verifyPayload(ctx, name, entries[name].mode, payloads[name]); err != nil {
			return fmt.Errorf("verify required LFS payload %q: %w", name, err)
		}
	}
	if names == nil {
		names = slices.Sorted(maps.Keys(entries))
	}
	for _, name := range names {
		if _, materialized := payloads[name]; materialized {
			continue
		}
		expected, ok := entries[name]
		if !ok {
			continue
		}
		actual, err := capture.verify(ctx, name, expected)
		if err != nil {
			return fmt.Errorf("verify %q: %w", name, err)
		}
		if actual != expected {
			return fmt.Errorf("working file %q differs from pinned Git bytes or mode", name)
		}
	}
	return nil
}

func (c snapshotCapture) verifyPayload(ctx context.Context, name, expectedMode string, expected model.LFSPayload) error {
	verified := false
	err := c.read(ctx, name, func(mode string, size int64, src io.Reader) error {
		if (mode != "100644" && mode != "100755") || mode != expectedMode || size != expected.Size {
			return errors.New("working file differs in mode or size from the pinned payload")
		}
		digest := sha256.New()
		n, err := io.Copy(digest, src)
		if err != nil {
			return err
		}
		verified = n == expected.Size && hex.EncodeToString(digest.Sum(nil)) == expected.ObjectID
		return nil
	})
	if err == nil && !verified {
		return errors.New("working bytes do not match the pinned payload")
	}
	return err
}
