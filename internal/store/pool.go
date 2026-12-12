package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"syscall"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// A process-lifetime guard keeps a conditional upgrade paused across Git
// operations without holding state.lock or changing the durable lease format.
// If the setup process dies, ordinary interrupted-setup recovery still works.
func (s *Store) tryPoolPauseLock(ctx context.Context) (*fileLock, error) {
	lock, err := s.acquireFileLock(ctx, filepath.Join(s.dir, "pool-pause.lock"), lockExclusive|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, fmt.Errorf("%w: builder pool setup requires the queue to stay paused. Wait for setup to finish, then check xq status and retry", ports.ErrMaintenanceDenied)
	}
	return lock, err
}

func (s *Store) AcquirePoolSetup(ctx context.Context, reg model.Registration, lease model.MaintenanceLease, condition ports.PoolCondition) (func(), error) {
	release := func() {}
	switch condition {
	case "", ports.PoolIfUnregistered:
	case ports.PoolIfPausedSingle:
		lock, err := s.tryPoolPauseLock(ctx)
		if err != nil {
			return nil, err
		}
		release = lock.release
	default:
		return nil, fmt.Errorf("%w: unknown pool condition %q", ports.ErrInvalidTransition, condition)
	}
	if err := s.acquireMaintenance(ctx, lease, &reg, condition); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// EnablePool preserves the queue and switches its state to the pool format in
// one transaction. The caller has provisioned and verified both worktrees.
func (s *Store) EnablePool(ctx context.Context, reg model.Registration, token string, identities [model.PoolSize]model.WorktreeIdentity, condition ports.PoolCondition) error {
	return s.mutate(ctx, "enable builder pool", false, func(st *state) (*state, bool, error) {
		snap := &st.snap
		if snap.Registration != reg || reg.Builder.Mode != model.BuilderDedicated {
			return nil, false, fmt.Errorf("%w: a builder pool requires a dedicated registration", ports.ErrRegistrationConflict)
		}
		if st.pool {
			if condition != "" {
				return nil, false, fmt.Errorf("%w: the builder pool is already enabled", ports.ErrRegistrationConflict)
			}
			return st, false, nil
		}
		// Older clients can still clear pause without checking our guard.
		if condition == ports.PoolIfPausedSingle && !snap.Paused {
			return nil, false, fmt.Errorf("%w: the queue was resumed during setup. Run xq pause before retrying", ports.ErrMaintenanceDenied)
		}
		if snap.Maintenance == nil || snap.Maintenance.Token != token ||
			snap.Maintenance.PoolSetupLock != identities[1].Lock {
			return nil, false, fmt.Errorf("%w: pool setup lease %q is not held", ports.ErrLeaseConflict, token)
		}
		snap.Maintenance = nil
		st.pool = true
		snap.Slots = make([]model.BuilderSlot, 0, model.PoolSize)
		for _, identity := range identities {
			snap.Slots = append(snap.Slots, model.BuilderSlot{CheckoutVerified: true, Identity: identity})
		}
		return st, true, nil
	})
}

// LocalizeCheckoutBlock releases a pool-wide hold after the worker verifies
// quiescence. The affected slot keeps its original recovery journal.
func (s *Store) LocalizeCheckoutBlock(ctx context.Context, token string, diagnostic model.Diagnostic) error {
	return s.mutate(ctx, "localize builder checkout block", false, func(st *state) (*state, bool, error) {
		for _, slot := range st.snap.Slots {
			b := slot.Block
			if b == nil || b.Token != token {
				continue
			}
			if !st.pool || !b.Shared || b.Diagnostic.Code != "checkout_activity_unverified" {
				return nil, false, fmt.Errorf("%w: the checkout mutation hold changed", ports.ErrLeaseConflict)
			}
			if b.Active != nil {
				job := findJob(st, b.Active.JobID)
				if job == nil || !job.Request.Isolated {
					return nil, false, fmt.Errorf("%w: exclusive job recovery must keep its pool-wide hold", ports.ErrInvalidTransition)
				}
				b.Active.Journal.ProcessStopped = true
			}
			b.Shared = false
			b.Diagnostic = diagnostic
			return st, true, nil
		}
		return nil, false, fmt.Errorf("%w: builder block %q is not current", ports.ErrLeaseConflict, token)
	})
}
