package assets

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"xcodequeue/internal/checkoutlock"
	"xcodequeue/internal/model"
)

// RestorePointers converts verified cached payloads back to their commit's
// pointers. The checkout owner must hold the lease and mutation lock in ctx
// and verify that paths are unstaged modifications with unchanged index entries.
func RestorePointers(ctx context.Context, checkout model.Builder, commit string, paths []string) error {
	if err := checkoutlock.CheckHeld(ctx, checkout); err != nil {
		return err
	}
	builder, commonDir := checkout.Path, checkout.GitCommonDir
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
	root, err := openBuilderRoot(ctx, checkout, commit)
	if err != nil {
		return err
	}
	defer root.Close()
	buffer := make([]byte, copyBufferSize)
	for _, p := range pointers {
		cachePath := filepath.Join(objectDir, p.oid[:2], p.oid[2:4], p.oid)
		if err := restorePointer(ctx, root, cachePath, p, buffer); err != nil {
			return fmt.Errorf("restore LFS pointer %q: %w", p.path, err)
		}
	}
	return nil
}

func restorePointer(ctx context.Context, root *builderRoot, cachePath string, p pointer, buffer []byte) error {
	// Retain the working copy if it may be the only copy of this payload.
	cache, _, err := openRegular(os.Lstat, os.Open, cachePath)
	if err != nil {
		return fmt.Errorf("inspect cached LFS payload: %w", err)
	}
	defer cache.Close()
	if err := verifyCopy(ctx, io.Discard, cache, p, buffer); err != nil {
		return fmt.Errorf("verify cached LFS payload: %w", err)
	}

	dir, name, err := root.openAssetDir(p.path)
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
	if err := verifyCopy(ctx, io.Discard, file, p, buffer); err != nil {
		return err
	}

	tempName := ".xq-lfs-" + rand.Text()
	if err := root.checkBinding(ctx); err != nil {
		return err
	}
	temp, err := dir.OpenFile(tempName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	replaced := false
	defer func() {
		if !replaced {
			_ = dir.Remove(tempName)
		}
	}()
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
	if err := root.checkBinding(ctx); err != nil {
		return err
	}
	if err := dir.Rename(tempName, name); err != nil {
		return err
	}
	replaced = true
	return nil
}
