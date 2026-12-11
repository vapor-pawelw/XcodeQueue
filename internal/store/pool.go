package store

import (
	"context"
	"fmt"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// EnablePool preserves the queue and switches its state to the pool format in
// one transaction. The caller has provisioned and verified both worktrees.
func (s *Store) EnablePool(ctx context.Context, reg model.Registration, token string, identities [model.PoolSize]model.WorktreeIdentity) error {
	return s.mutate(ctx, "enable builder pool", false, func(st *state) (*state, bool, error) {
		snap := &st.snap
		if snap.Registration != reg || reg.Builder.Mode != model.BuilderDedicated {
			return nil, false, fmt.Errorf("%w: a builder pool requires a dedicated registration", ports.ErrRegistrationConflict)
		}
		if st.pool {
			return st, false, nil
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
