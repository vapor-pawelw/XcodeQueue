package store

import (
	"context"
	"fmt"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// EnablePool preserves the queue and switches its state to the pool format in
// one transaction. The caller has provisioned and verified both worktrees.
func (s *Store) EnablePool(ctx context.Context, reg model.Registration, token string) error {
	return s.mutate(ctx, "enable builder pool", false, func(st *state) (*state, bool, error) {
		snap := &st.snap
		if snap.Registration != reg || reg.Builder.Mode != model.BuilderDedicated {
			return nil, false, fmt.Errorf("%w: a builder pool requires a dedicated registration", ports.ErrRegistrationConflict)
		}
		if st.pool {
			return st, false, nil
		}
		if snap.Maintenance == nil || snap.Maintenance.Token != token {
			return nil, false, fmt.Errorf("%w: pool setup lease %q is not held", ports.ErrLeaseConflict, token)
		}
		snap.Maintenance = nil
		st.pool = true
		snap.Slots = append(snap.Slots, model.BuilderSlot{CheckoutVerified: true})
		return st, true, nil
	})
}
