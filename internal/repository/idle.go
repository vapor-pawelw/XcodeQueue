package repository

import (
	"context"

	"xcodequeue/internal/checkoutlock"
	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// CheckIdleLock uses the recorded identity without invoking SingleBuilder,
// which can migrate an unbound registration under worker ownership.
func (r *Repository) CheckIdleLock(ctx context.Context, snapshot model.QueueSnapshot, index int) error {
	reg := snapshot.Registration
	if len(snapshot.Slots) != 0 {
		b := reg.PoolBuilder(index)
		b.Identity = snapshot.Slots[index].Identity
		return checkoutlock.ProbeIdle(b)
	}
	record, err := r.readyRegistration(ctx, reg.Repository)
	if err != nil {
		return err
	}
	if record.Registration != reg {
		return ports.ErrRegistrationConflict
	}
	b, err := record.builder()
	if err != nil {
		return err
	}
	return checkoutlock.ProbeIdle(b)
}
