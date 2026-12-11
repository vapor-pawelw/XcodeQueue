package assets

import (
	"context"

	"xcodequeue/internal/model"
)

// PointerIdentity is the payload identity recorded by an LFS pointer.
type PointerIdentity = model.LFSPayload

// TreePointers inspects local Git objects from a commit or tree without
// requiring a checkout or accessing the LFS cache.
func TreePointers(ctx context.Context, worktree, tree string) (map[string]PointerIdentity, error) {
	pointers, err := commitPointers(ctx, worktree, tree, nil)
	if err != nil {
		return nil, err
	}
	result := make(map[string]PointerIdentity, len(pointers))
	for _, pointer := range pointers {
		result[pointer.path] = PointerIdentity{ObjectID: pointer.oid, Size: pointer.size}
	}
	return result, nil
}
