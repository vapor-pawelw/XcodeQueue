package assets

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// RestorePointers converts verified cached payloads back to their commit's
// pointers. The checkout owner must hold the lease and verify that paths are
// unstaged modifications with unchanged index entries before calling this.
func RestorePointers(ctx context.Context, builder, commonDir, commit string, paths []string) error {
	if err := verifyCheckout(ctx, builder, commonDir, commit); err != nil {
		return err
	}
	pointers, err := commitPointers(ctx, builder, commit, paths)
	if err != nil {
		return err
	}
	objectDir, err := cacheObjectDir(ctx, builder, commonDir)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(builder)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, p := range pointers {
		cachePath := filepath.Join(objectDir, p.oid[:2], p.oid[2:4], p.oid)
		if err := restorePointer(ctx, root, cachePath, p); err != nil {
			return fmt.Errorf("restore LFS pointer %q: %w", p.path, err)
		}
	}
	return nil
}

func restorePointer(ctx context.Context, root *os.Root, cachePath string, p pointer) error {
	// Retain the working copy if it may be the only copy of this payload.
	cache, _, err := openRegular(os.Lstat, os.Open, cachePath)
	if err != nil {
		return fmt.Errorf("inspect cached LFS payload: %w", err)
	}
	defer cache.Close()
	if err := verifyCopy(ctx, io.Discard, cache, p); err != nil {
		return fmt.Errorf("verify cached LFS payload: %w", err)
	}

	dir, name, err := openAssetDir(root, p.path)
	if err != nil {
		return err
	}
	defer dir.Close()
	file, before, err := openRegular(dir.Lstat, dir.Open, name)
	if err != nil {
		return err
	}
	defer file.Close()
	if (before.Mode()&0100 != 0) != p.executable {
		return errors.New("working file executable bit differs from the commit")
	}
	if err := verifyCopy(ctx, io.Discard, file, p); err != nil {
		return err
	}

	tempName := ".xq-lfs-" + rand.Text()
	temp, err := dir.OpenFile(tempName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer dir.Remove(tempName)
	_, writeErr := temp.Write(p.raw)
	if err := errors.Join(writeErr, temp.Chmod(before.Mode().Perm()), temp.Close()); err != nil {
		return err
	}
	latest, err := root.Lstat(filepath.FromSlash(p.path))
	if err != nil {
		return err
	}
	if !os.SameFile(before, latest) || before.Mode() != latest.Mode() ||
		before.Size() != latest.Size() || !before.ModTime().Equal(latest.ModTime()) {
		return errors.New("working file changed during LFS verification")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return dir.Rename(tempName, name)
}
