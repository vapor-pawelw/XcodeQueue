package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

type doctorReport struct {
	SchemaVersion    int                       `json:"schema_version"`
	StateDir         string                    `json:"state_dir,omitempty"`
	Builder          *model.BuilderStatus      `json:"builder,omitempty"`
	CheckoutVerified *bool                     `json:"checkout_verified,omitempty"`
	Paused           *bool                     `json:"paused,omitempty"`
	DispatchState    model.DispatchState       `json:"dispatch_state,omitempty"`
	ReadyToEdit      bool                      `json:"ready_to_edit"`
	Builders         []model.BuilderSlotStatus `json:"builders,omitempty"`
	ActiveJobIDs     []string                  `json:"active_job_ids,omitempty"`
	DispatchHeld     bool                      `json:"dispatch_held,omitempty"`
	ActiveJobID      string                    `json:"active_job_id,omitempty"`
	Maintenance      bool                      `json:"maintenance_active"`
	QueuedCount      *int                      `json:"queued_count,omitempty"`
	BlockingJobs     []blockingJob             `json:"blocking_jobs,omitempty"`
	Diagnostics      []model.Diagnostic        `json:"diagnostics"`
}

// Never infer a blocking job from log text, the latest failure or the
// current history window. Only a slot's retained lease identifies it.
type blockingJob struct {
	Slot             string           `json:"slot"`
	Job              string           `json:"job"`
	Outcome          model.JobOutcome `json:"outcome,omitempty"`
	ExitCode         *int             `json:"exit_code,omitempty"`
	DiagnosticCode   string           `json:"diagnostic_code,omitempty"`
	RecheckAvailable bool             `json:"recheck_available"`
}

func (c *CLI) doctor(ctx context.Context, loc model.Location, discoverErr error, asJSON bool, out io.Writer) error {
	report := doctorReport{
		SchemaVersion: model.StatusSchemaVersion,
		StateDir:      loc.Repository.StateDir,
		Diagnostics:   []model.Diagnostic{},
	}

	checkErr := discoverErr
	code := "repository_unavailable"
	if checkErr == nil {
		code = "registration_unavailable"
		q, err := c.registeredQueue(ctx, loc)
		checkErr = err
		if err == nil {
			code = "state_unavailable"
			snapshot, err := c.currentSnapshot(ctx, q, "doctor", true)
			checkErr = err
			if err == nil {
				report.record(snapshot)
			}
		}
	}
	if checkErr != nil {
		switch {
		case errors.Is(checkErr, ports.ErrNotRepository):
			code = "not_repository"
		case errors.Is(checkErr, ports.ErrUnregistered):
			code = "unregistered"
		case errors.Is(checkErr, ports.ErrStateMissing):
			code = "state_missing"
		case errors.Is(checkErr, ports.ErrInvalidState):
			code = "invalid_state"
		}
		report.Diagnostics = append(report.Diagnostics, model.Diagnostic{Code: code, Message: checkErr.Error()})
	} else if report.Builder.BlockReason != nil {
		reason := *report.Builder.BlockReason
		if reason.Hint == "" {
			reason.Hint = "Inspect the builder and run xq recover."
		}
		report.Diagnostics = append(report.Diagnostics, reason)
		checkErr = fmt.Errorf("builder %s: %s %s", report.Builder.Health, reason.Message, reason.Hint)
	}

	return errors.Join(checkErr, report.write(out, asJSON))
}

func (report *doctorReport) record(snapshot model.QueueSnapshot) {
	snapshot = withRecheckHints(snapshot, "")
	builder := toBuilderStatus(snapshot)
	report.Builder = &builder
	report.CheckoutVerified = &snapshot.CheckoutVerified
	report.Paused = &snapshot.Paused
	report.DispatchState = snapshot.DispatchState()
	report.ReadyToEdit = snapshot.PausedAndIdle()
	report.Maintenance = snapshot.Maintenance != nil
	queued := 0
	for i := range snapshot.Jobs {
		if snapshot.Jobs[i].Phase == model.PhaseQueued {
			queued++
		}
	}
	report.QueuedCount = &queued
	for i, slot := range snapshot.BuilderSlots() {
		if slot.Block == nil || slot.Block.Active == nil {
			continue
		}
		job := findStoredJob(snapshot, slot.Block.Active.JobID)
		if job == nil {
			continue
		}
		index, token := snapshot.JobRecheck(*job)
		entry := blockingJob{
			Slot: model.SlotID(i), Job: model.JobReference(job.Sequence),
			Outcome: job.Outcome, ExitCode: job.ExitCode, RecheckAvailable: index == i && token != "",
		}
		if job.Diagnostic != nil {
			entry.DiagnosticCode = job.Diagnostic.Code
		}
		report.BlockingJobs = append(report.BlockingJobs, entry)
	}
	if len(snapshot.Slots) != 0 {
		report.SchemaVersion = model.PoolStatusSchemaVersion
		report.Builders, report.ActiveJobIDs, report.DispatchHeld = poolStatus(snapshot)
		verified := true
		for _, slot := range snapshot.Slots {
			verified = verified && slot.CheckoutVerified
		}
		report.CheckoutVerified = &verified
	} else {
		report.ActiveJobID = model.ActiveJobReference(snapshot)
		report.DispatchHeld = snapshot.DispatchHeld()
	}
}

func (report doctorReport) write(out io.Writer, asJSON bool) error {
	if asJSON {
		return json.NewEncoder(out).Encode(report)
	}
	var text strings.Builder
	if report.StateDir != "" {
		fmt.Fprintf(&text, "Queue state at %s\n", report.StateDir)
	}
	if report.Builder != nil {
		describeQueueBuilders(&text, *report.Builder, report.Builders, report.DispatchHeld)
		describeQueueState(&text, report.DispatchState, *report.Paused, report.ReadyToEdit)
		fmt.Fprintf(&text, "Checkout verified: %t\n", *report.CheckoutVerified)
		if report.ActiveJobID != "" {
			fmt.Fprintf(&text, "Active job: %s\n", report.ActiveJobID)
		}
		if report.Maintenance {
			fmt.Fprintln(&text, "Maintenance lease is active.")
		}
	}
	for _, diagnostic := range report.Diagnostics {
		if report.Builder != nil && report.Builder.BlockReason != nil && *report.Builder.BlockReason == diagnostic {
			continue // Already shown with the affected builder.
		}
		describeDiagnostic(&text, diagnostic)
	}
	_, err := io.WriteString(out, text.String())
	return err
}
