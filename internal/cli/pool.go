package cli

import (
	"context"
	"fmt"
	"strings"

	"xcodequeue/internal/model"
)

func poolStatus(snapshot model.QueueSnapshot) (builders []model.BuilderSlotStatus, active []string, held bool) {
	for i, slot := range snapshot.Slots {
		builder := model.BuilderSlotStatus{
			ID: model.SlotID(i), Path: snapshot.Registration.PoolBuilder(i).Path,
			OutputDir: snapshot.Registration.SlotOutputDir(i),
			Health:    model.BuilderHealthy, CheckoutVerified: slot.CheckoutVerified,
		}
		if slot.Block != nil {
			builder.Health, builder.BlockReason = model.BuilderBlocked, &slot.Block.Diagnostic
			held = held || slot.Block.Shared
		}
		if slot.Active != nil {
			job := findStoredJob(snapshot, slot.Active.JobID)
			if job != nil {
				builder.ActiveJobID = model.JobReference(job.Sequence)
				active = append(active, builder.ActiveJobID)
			}
		}
		builders = append(builders, builder)
	}
	return builders, active, held
}

func describeQueueBuilders(out *strings.Builder, summary model.BuilderStatus, builders []model.BuilderSlotStatus, held bool) {
	if len(builders) == 0 {
		describeBuilder(out, summary)
		if held {
			fmt.Fprintln(out, "Dispatch held during builder pool setup.")
		}
		return
	}
	fmt.Fprintf(out, "Builder pool %s (%d dedicated slots)\n", summary.Health, len(builders))
	if held {
		fmt.Fprintln(out, "Dispatch held across the pool until recovery.")
	}
	for _, builder := range builders {
		fmt.Fprintf(out, "  %s %s at %s", builder.ID, builder.Health, builder.Path)
		if builder.ActiveJobID != "" {
			fmt.Fprintf(out, " · active job %s", builder.ActiveJobID)
		}
		fmt.Fprintf(out, "\n    Output directory: %s\n", builder.OutputDir)
		if builder.BlockReason != nil {
			describeDiagnostic(out, *builder.BlockReason)
		}
	}
}

func (c *CLI) inspectSlots(ctx context.Context, snapshot *model.QueueSnapshot) {
	if len(snapshot.Slots) == 0 {
		if snapshot.Block == nil {
			if _, err := c.repository.Registration(ctx, snapshot.Registration.Repository); err != nil {
				snapshot.CheckoutVerified = false
				snapshot.Block = &model.BuilderBlock{Diagnostic: model.Diagnostic{
					Code: "checkout_unverified", Message: err.Error(),
					Hint: "Return the registered builder to its original path and run xq recover.",
				}}
			}
		}
		return
	}
	check, ok := c.worker.(interface {
		VerifyPoolSlot(context.Context, model.Registration, int) error
	})
	if !ok {
		return
	}
	for i := range snapshot.Slots {
		slot := &snapshot.Slots[i]
		if !slot.CheckoutVerified || snapshot.Maintenance != nil {
			continue
		}
		if err := check.VerifyPoolSlot(ctx, snapshot.Registration, i); err != nil {
			slot.CheckoutVerified = false
			slot.Block = &model.BuilderBlock{Diagnostic: model.Diagnostic{
				Code: "slot_unverified", Message: err.Error(), Hint: "Inspect this slot and run xq recover.",
			}}
		}
	}
}
