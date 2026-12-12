// Package assets materializes staged Git LFS pointers from the local cache.
package assets

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
	"xcodequeue/internal/worktreeid"
)

// Materializer implements the offline asset check under the runner's builder lease.
type Materializer struct{}

var _ ports.Assets = Materializer{}

func (Materializer) Materialize(ctx context.Context, request ports.AssetRequest) (diagnostics []model.AssetDiagnostic, err error) {
	defer func() {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	builder := request.Registration.Builder.Path
	commonDir := request.Registration.Repository.GitCommonDir
	if err := verifyCheckout(ctx, builder, commonDir, request.Commit); err != nil {
		return nil, err
	}
	pointers, err := commitPointers(ctx, builder, request.Commit, request.RequiredPaths)
	if err != nil || len(pointers) == 0 {
		return nil, err
	}
	objectDir, err := cacheObjectDir(ctx, builder, commonDir)
	if err != nil {
		return nil, err
	}
	root, err := openBuilderRoot(ctx, request.Registration.Builder)
	if err != nil {
		return nil, fmt.Errorf("open builder: %w", err)
	}
	defer root.Close()

	buffer := make([]byte, copyBufferSize)
	var failures []error
	for _, pointer := range pointers {
		if err := ctx.Err(); err != nil {
			return diagnostics, err
		}
		cachePath := filepath.Join(objectDir, pointer.oid[:2], pointer.oid[2:4], pointer.oid)
		err := materialize(ctx, root, cachePath, pointer, buffer)
		switch {
		case err == nil:
			if request.Materialized != nil {
				request.Materialized[pointer.path] = model.LFSPayload{ObjectID: pointer.oid, Size: pointer.size}
			}
		case errors.Is(err, errCacheMissing), errors.Is(err, errCacheInvalid):
			diagnostic := model.AssetDiagnostic{Path: pointer.path, ObjectID: pointer.oid}
			if errors.Is(err, errCacheMissing) {
				diagnostic.Code = "missing_lfs_object"
				diagnostic.Message = "The required LFS object is missing from the local cache."
				diagnostic.Hint = "Run git lfs fetch <remote> <commit> for this repository, then retry."
			} else {
				diagnostic.Code = "invalid_lfs_object"
				diagnostic.Message = "The cached LFS object does not contain the expected payload."
				diagnostic.Hint = "Check the local LFS cache with git lfs fsck and fetch the object manually before retrying."
			}
			diagnostics = append(diagnostics, diagnostic)
		default:
			failures = append(failures, fmt.Errorf("materialize LFS path %q: %w", pointer.path, err))
		}
	}
	if len(diagnostics) > 0 {
		failures = append(failures, ports.ErrAssetsMissing)
	}
	return diagnostics, errors.Join(failures...)
}

// Pointer discovery can be slow. Resolve the real Git directory again
// before opening the checkout for writes, including during restoration.
func openBuilderRoot(ctx context.Context, b model.Builder) (*os.Root, error) {
	if b.Identity.Root.Inode == 0 {
		return os.OpenRoot(b.Path)
	}
	raw, err := git(ctx, b.Path, "rev-parse", "--absolute-git-dir").Output()
	if err != nil {
		return nil, fmt.Errorf("resolve builder Git directory: %w", err)
	}
	gitDir, err := filepath.EvalSymlinks(strings.TrimSuffix(string(raw), "\n"))
	if err != nil {
		return nil, err
	}
	return worktreeid.OpenRoot(b, gitDir)
}
