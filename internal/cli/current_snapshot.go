package cli

import (
	"context"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

func (c *CLI) currentSnapshot(ctx context.Context, q queue, command string, inspect bool) (model.QueueSnapshot, error) {
	revision := observeRevision(q.store)
	if revision.file != nil {
		defer revision.file.Close()
	}
	snapshot, err := q.snapshot(ctx)
	if err != nil {
		return model.QueueSnapshot{}, err
	}
	if len(snapshot.Slots) == 0 {
		switch {
		case command == "run" || command == "resume" && snapshot.Active == nil:
			verified, verifyErr := c.repository.Registration(ctx, q.reg.Repository)
			if verifyErr != nil {
				return model.QueueSnapshot{}, verifyErr
			}
			if verified != q.reg {
				return model.QueueSnapshot{}, ports.ErrRegistrationConflict
			}
		case inspect && snapshot.Block == nil:
			c.inspectSlots(ctx, &snapshot)
		default:
			return snapshot, nil
		}
		if !revision.current() {
			verificationBlock := snapshot.Block
			snapshot, err = q.snapshot(ctx)
			if err != nil {
				return model.QueueSnapshot{}, err
			}
			if inspect && len(snapshot.Slots) == 0 && snapshot.Block == nil && verificationBlock != nil {
				snapshot.CheckoutVerified = false
				snapshot.Block = verificationBlock
			}
		}
	}
	if inspect && len(snapshot.Slots) != 0 {
		checked := make(slotChecks)
		for err == nil && checked.inspect(ctx, c, &snapshot) && !revision.current() {
			snapshot, err = q.snapshot(ctx)
		}
	}
	if err == nil && inspect && snapshot.PausedAndIdle() {
		c.inspectIdleLocks(ctx, &snapshot)
	}
	return snapshot, err
}
