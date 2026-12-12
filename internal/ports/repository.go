// Package ports defines the contracts between XcodeQueue's component packages.
package ports

import (
	"context"
	"errors"

	"xcodequeue/internal/model"
)

var (
	ErrNotRepository        = errors.New("not a Git worktree")
	ErrUnregistered         = errors.New("builder is not registered")
	ErrRegistrationConflict = errors.New("existing builder registration differs")
	ErrPinConflict          = errors.New("job ref points to a different commit")
)

// Repository is owned by internal/repository (XQ-02). Paths in its results are
// absolute except Location.WorkingDir and Source.WorkingDir. Its implementation
// owns Git calls, canonicalization, setup locking and default root resolution.
type Repository interface {
	// Discover identifies the repository and caller's location. It returns
	// ErrNotRepository for a directory outside a Git worktree.
	Discover(ctx context.Context, cwd string) (model.Location, error)

	// Registration reads the existing registration or returns ErrUnregistered.
	Registration(ctx context.Context, repo model.Repository) (model.Registration, error)

	// CheckIdleLock probes an existing checkout lock without waiting or
	// enrolling a legacy builder. A single builder uses index zero.
	CheckIdleLock(ctx context.Context, snapshot model.QueueSnapshot, index int) error

	// SingleBuilder loads the checkout binding for the worker lock owner.
	// Only an idle queue can acquire a missing legacy binding. The worker
	// must verify it against the live checkout before each operation.
	SingleBuilder(ctx context.Context, snapshot model.QueueSnapshot) (model.Builder, error)

	// Setup creates or reads an identical registration under a setup lock.
	// ErrRegistrationConflict preserves any existing incompatible registration.
	// A partial setup returns an error identifying the worktree and state paths.
	Setup(ctx context.Context, repo model.Repository, mode model.BuilderMode) (model.Registration, error)

	// ResolveSource selects and verifies the caller's full HEAD object ID. An
	// unborn HEAD or unavailable source returns an error before admission.
	ResolveSource(ctx context.Context, loc model.Location) (model.SourceSelection, error)

	// ResolveSnapshot makes a deterministic child of HEAD from the caller's
	// worktree bytes. Includes are exact untracked paths relative to its root.
	// The returned commit needs the same admission pin as any other source.
	ResolveSnapshot(ctx context.Context, loc model.Location, builder model.Builder, includes []string) (model.SourceSelection, error)

	// Pin creates the queue-owned ref refs/xcodequeue/jobs/<jobID> at commit.
	// The operation is idempotent for the same ID and commit.
	Pin(ctx context.Context, repo model.Repository, jobID, commit string) error

	// Unpin removes that ref only if it still points at commit. A missing ref
	// is success. Pin and Unpin return ErrPinConflict for a different object.
	Unpin(ctx context.Context, repo model.Repository, jobID, commit string) error
}

// PoolRepository separates queue identity from the health of individual worktrees.
type PoolRepository interface {
	ReadRegistration(context.Context, model.Repository) (model.Registration, error)
	// SetupPoolIf holds setup ownership through fresh creation. For an
	// existing builder, enable must recheck registration under worker ownership.
	SetupPoolIf(context.Context, model.Repository, PoolCondition, Store, func(model.Registration) error) (model.Registration, error)
	PreparePool(context.Context, model.Registration) ([model.PoolSize]model.WorktreeIdentity, error)
}

// CheckoutIdentityVerifier verifies the identity bound to a registered builder.
type CheckoutIdentityVerifier interface {
	VerifyIdentity(context.Context, model.Builder) error
}
