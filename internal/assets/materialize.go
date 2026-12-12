package assets

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

var (
	errCacheMissing = errors.New("missing cached LFS object")
	errCacheInvalid = errors.New("invalid cached LFS object")
	errPayload      = errors.New("LFS payload does not match the pointer")
)

const copyBufferSize = 32 << 10

func materialize(ctx context.Context, root *builderRoot, cachePath string, p pointer, buffer []byte) error {
	dir, base, err := root.openAssetDir(p.path)
	if err != nil {
		return err
	}
	defer dir.Close()
	current, info, err := openRegular(dir.Lstat, dir.Open, base)
	if err != nil {
		return err
	}
	defer current.Close()
	if info.Size() == p.size {
		err := verifyCopy(ctx, io.Discard, current, p, buffer)
		if !errors.Is(err, errPayload) {
			return err
		}
	}
	if err := matchPointer(current, info, p); err != nil {
		return err
	}

	cache, cacheInfo, err := openRegular(os.Lstat, os.Open, cachePath)
	if errors.Is(err, os.ErrNotExist) {
		return errCacheMissing
	}
	if err != nil {
		return fmt.Errorf("open cached LFS object: %w", err)
	}
	defer cache.Close()
	if cacheInfo.Size() != p.size {
		return errCacheInvalid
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
	defer temp.Close()
	err = verifyCopy(ctx, temp, cache, p, buffer)
	if errors.Is(err, errPayload) {
		return errCacheInvalid
	}
	if err != nil {
		return err
	}
	if err := temp.Chmod(info.Mode().Perm()); err != nil {
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}

	// Recheck the staged file before replacing it after a potentially large copy.
	latest, err := root.Lstat(filepath.FromSlash(p.path))
	if err != nil {
		return err
	}
	if !os.SameFile(info, latest) || info.Mode() != latest.Mode() {
		return errors.New("staged file changed during LFS materialization")
	}
	if err := matchPointer(current, latest, p); err != nil {
		return err
	}
	if err := root.checkBinding(ctx); err != nil {
		return err
	}
	if err := dir.Rename(tempName, base); err != nil {
		return err
	}
	replaced = true
	return nil
}

func (root *builderRoot) openAssetDir(name string) (*os.Root, string, error) {
	if !validPath(name) {
		return nil, "", errors.New("unsafe LFS path")
	}
	name = filepath.FromSlash(name)
	var parent string
	var parentInfo os.FileInfo
	for _, part := range strings.Split(filepath.Dir(name), string(filepath.Separator)) {
		parent = filepath.Join(parent, part)
		info, err := root.Lstat(parent)
		if err != nil {
			return nil, "", err
		}
		if !info.IsDir() {
			return nil, "", fmt.Errorf("LFS path parent %q is not a directory", parent)
		}
		parentInfo = info
	}
	dir, err := root.OpenRoot(parent)
	if err != nil {
		return nil, "", err
	}
	opened, err := dir.Stat(".")
	if err != nil || !os.SameFile(parentInfo, opened) {
		dir.Close()
		return nil, "", errors.New("LFS path parent changed while opening")
	}
	return dir, filepath.Base(name), nil
}

func openRegular(lstat func(string) (os.FileInfo, error), open func(string) (*os.File, error), name string) (*os.File, os.FileInfo, error) {
	info, err := lstat(name)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%q is not a regular file", name)
	}
	file, err := open(name)
	if err != nil {
		return nil, nil, err
	}
	opened, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, nil, err
	}
	if !os.SameFile(info, opened) {
		file.Close()
		return nil, nil, fmt.Errorf("%q changed while opening", name)
	}
	return file, opened, nil
}

func matchPointer(file *os.File, info os.FileInfo, p pointer) error {
	if info.Size() == int64(len(p.raw)) {
		var data [pointerLimit]byte
		n, err := file.ReadAt(data[:len(p.raw)+1], 0)
		if err != nil && err != io.EOF {
			return err
		}
		if n == len(p.raw) && bytes.Equal(data[:n], p.raw) {
			return nil
		}
	}
	return errors.New("working file differs from both the staged pointer and its expected payload")
}

func verifyCopy(ctx context.Context, dst io.Writer, src io.Reader, p pointer, buffer []byte) error {
	hash := sha256.New()
	writer := io.MultiWriter(dst, hash)
	var small bytes.Buffer
	if p.size < pointerLimit {
		writer = io.MultiWriter(dst, hash, &small)
	}
	reader := contextReader{ctx: ctx, src: src}
	count, err := io.CopyBuffer(writer, io.LimitReader(reader, p.size), buffer)
	if err != nil {
		return err
	}
	var extra [1]byte
	if _, err := io.ReadFull(reader, extra[:]); err != io.EOF {
		if err != nil {
			return err
		}
		return errPayload
	}
	var digest [sha256.Size]byte
	var encoded [sha256.Size * 2]byte
	hex.Encode(encoded[:], hash.Sum(digest[:0]))
	if count != p.size || string(encoded[:]) != p.oid {
		return errPayload
	}
	if p.size < pointerLimit {
		if _, found, _ := parsePointer(small.Bytes()); found {
			return errPayload
		}
	}
	return nil
}

type contextReader struct {
	ctx context.Context
	src io.Reader
}

func (r contextReader) Read(data []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.src.Read(data)
}
