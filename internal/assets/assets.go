// Package assets materializes staged Git LFS pointers from the local cache.
package assets

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"xcodequeue/internal/checkoutlock"
	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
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

	checkout := request.Registration.Builder
	ctx, release, err := checkoutlock.Acquire(ctx, checkout)
	if err != nil {
		return nil, err
	}
	defer release()

	builder := checkout.Path
	commonDir := request.Registration.Repository.GitCommonDir
	if err := verifyCheckout(ctx, builder, commonDir, request.Commit); err != nil {
		return nil, err
	}
	pointers, err := commitPointers(ctx, builder, request.Commit, request.RequiredPaths)
	if err != nil {
		return nil, err
	}
	if len(pointers) == 0 {
		return nil, checkoutlock.CheckHeld(ctx, checkout)
	}
	objectDir, err := cacheObjectDir(ctx, builder, commonDir)
	if err != nil {
		return nil, err
	}
	root, err := openBuilderRoot(ctx, checkout, request.Commit)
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
		case errors.Is(err, checkoutlock.ErrUnverified), errors.Is(err, ports.ErrCheckoutUnsafe):
			// A lost checkout invalidates the whole batch. Keep earlier cache
			// diagnostics without reporting this failure as a missing object.
			return diagnostics, fmt.Errorf("materialize LFS path %q: %w", pointer.path, err)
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
	// A batch of already materialized or unavailable objects can spend a
	// long time hashing without reaching another write.
	if err := root.checkBinding(ctx); err != nil {
		return diagnostics, err
	}
	if len(diagnostics) > 0 {
		failures = append(failures, ports.ErrAssetsMissing)
	}
	return diagnostics, errors.Join(failures...)
}
