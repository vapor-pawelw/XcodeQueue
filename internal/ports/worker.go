package ports

import (
	"context"
	"errors"

	"xcodequeue/internal/model"
)

var (
	ErrBuilderBusy           = errors.New("builder checkout is temporarily busy")
	ErrCheckoutUnsafe        = errors.New("builder checkout safety could not be verified")
	ErrAssetsMissing         = errors.New("required LFS objects are missing")
	ErrWorkerUnavailable     = errors.New("queue worker could not be activated")
	ErrRecoveryUnsafe        = errors.New("queue recovery safety could not be verified")
	ErrSnapshotSourceBuilder = errors.New("snapshot requires a task worktree separate from the registered builder")
)

// Checkout is owned by internal/checkout (XQ-05). Only the registered Builder
// is eligible for mutation. The runner must hold the lease, save the original
// checkout and write staging intent before calling Stage.
type Checkout interface {
	// Preflight inspects the current checkout without mutating it. It returns
	// ErrBuilderBusy for tracked changes or collisions that prevent safe
	// staging, and ErrCheckoutUnsafe if the starting state is unverifiable.
	Preflight(ctx context.Context, builder model.Builder, commit string) (model.SavedCheckout, error)

	// Stage checks out the pinned commit detached after revalidating the
	// restore point and collision checks. A failed stage may have mutated the
	// checkout. Consult Restore before releasing the lease.
	Stage(ctx context.Context, builder model.Builder, commit string, saved model.SavedCheckout) error

	// Restore safely restores and verifies the original checkout after staging
	// was attempted. It also handles the already-restored or partially staged
	// case. It returns ErrCheckoutUnsafe when it cannot verify restoration.
	Restore(ctx context.Context, builder model.Builder, commit string, saved model.SavedCheckout) error
}

// SnapshotCheckout stages raw Git files under the same lease and recovery
// contract as Checkout. Verification checks the final tree, including
// required LFS payloads, immediately before launch.
type SnapshotCheckout interface {
	PreflightSnapshot(ctx context.Context, builder model.Builder, source model.Source) (model.SavedCheckout, error)
	StageSnapshot(ctx context.Context, builder model.Builder, source model.Source, saved model.SavedCheckout) error
	VerifySnapshot(ctx context.Context, builder model.Builder, commit string, payloads map[string]model.LFSPayload) error
	RestoreSnapshot(ctx context.Context, builder model.Builder, commit string, saved model.SavedCheckout) error
}

// StateUpgrader serializes a format-changing write with the existing worker
// lock and hands that same lock to a compatible worker. The two errors keep
// activation failures distinct from already-committed or uncertain writes.
type StateUpgrader interface {
	UpgradeState(ctx context.Context, reg model.Registration, write func(context.Context) error) (activationErr, writeErr error)
}

// Assets is owned by internal/assets (XQ-06). Materialize checks the staged
// commit, uses cached LFS objects and verifies payloads. RequiredPaths nil
// selects all LFS paths. A non-nil list selects the explicit repo-relative paths.
// It never fetches over the network. Missing objects return path/OID diagnostics
// with ErrAssetsMissing. Cancellation returns the context error and any
// diagnostics already found. Any error prevents child launch.
type Assets interface {
	Materialize(ctx context.Context, request AssetRequest) ([]model.AssetDiagnostic, error)
}

type AssetRequest struct {
	Registration  model.Registration
	Commit        string
	RequiredPaths []string
	// If supplied, record the pinned payload for each selected path whose
	// materialization succeeded. The caller supplies an empty map.
	Materialized map[string]model.LFSPayload
}

// Worker is owned by internal/runner (XQ-09). The CLI calls it through this port.
// The runner owns worker lifetime locking, recovery and polling cross-process
// cancellations from Store.
type Worker interface {
	// Activate ensures an independent worker is live, or arranges its
	// race-safe startup. Repeated calls coalesce. A successful result does not
	// promise dispatch. Failure wraps ErrWorkerUnavailable and leaves any
	// already-admitted job and its pin durable.
	Activate(ctx context.Context, reg model.Registration) error

	// Recover checks durable lease evidence, process activity and the builder
	// checkout before clearing a block. It is idempotent on a safe queue and
	// returns ErrRecoveryUnsafe with a diagnostic if verification fails.
	Recover(ctx context.Context, reg model.Registration) error
}
