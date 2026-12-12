package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"xcodequeue/internal/model"
)

func writeStatus(out io.Writer, snapshot model.QueueSnapshot, job *model.Job, asJSON bool, historyLimit *int, now time.Time) error {
	if job != nil {
		status := toJobStatus(*job, now)
		if asJSON {
			return json.NewEncoder(out).Encode(model.SingleJobStatus{SchemaVersion: model.StatusSchemaVersion, Job: status})
		}
		return writeJobWithBuilder(out, status, snapshot)
	}

	status := toQueueStatus(snapshot, historyLimit, now)
	if asJSON {
		return json.NewEncoder(out).Encode(status)
	}
	var text strings.Builder
	fmt.Fprintf(&text, "Queue paused: %t\nReady to edit: %t\n", status.Paused, status.ReadyToEdit)
	describeQueueBuilders(&text, status.Builder, status.Builders, status.DispatchHeld)
	if status.ActiveJobID != "" {
		fmt.Fprintf(&text, "Active job: %s\n", status.ActiveJobID)
	}
	if status.OmittedHistory > 0 {
		fmt.Fprintf(&text, "Completed jobs omitted: %d\n", status.OmittedHistory)
	} else if len(status.Jobs) == 0 {
		fmt.Fprintln(&text, "No jobs.")
	}
	for _, job := range status.Jobs {
		describeJob(&text, job)
	}
	_, err := io.WriteString(out, text.String())
	return err
}

func toQueueStatus(snapshot model.QueueSnapshot, historyLimit *int, now time.Time) model.QueueStatus {
	// Completions can be interleaved with active and queued jobs. Count
	// only terminal rows so we can skip the oldest before formatting them.
	skip := 0
	if historyLimit != nil && *historyLimit < len(snapshot.Jobs) {
		for i := range snapshot.Jobs {
			if snapshot.Jobs[i].Outcome != "" {
				skip++
			}
		}
		skip = max(0, skip-*historyLimit)
	}
	status := model.QueueStatus{
		GuardedAbort:   true,
		SchemaVersion:  model.StatusSchemaVersion,
		Paused:         snapshot.Paused,
		Builder:        toBuilderStatus(snapshot),
		ReadyToEdit:    readyToEdit(snapshot),
		OmittedHistory: skip,
		Jobs:           make([]model.JobStatus, 0, len(snapshot.Jobs)-skip),
	}
	if len(snapshot.Slots) == 0 {
		status.ActiveJobID = model.ActiveJobReference(snapshot)
		status.DispatchHeld = snapshot.DispatchHeld()
	} else {
		status.SchemaVersion = model.PoolStatusSchemaVersion
		status.Builders, status.ActiveJobIDs, status.DispatchHeld = poolStatus(snapshot)
	}
	// The store returns snapshots in ascending admission sequence.
	for i := range snapshot.Jobs {
		if skip > 0 && snapshot.Jobs[i].Outcome != "" {
			skip--
			continue
		}
		status.Jobs = append(status.Jobs, toJobStatus(snapshot.Jobs[i], now))
	}
	return status
}

func toBuilderStatus(snapshot model.QueueSnapshot) model.BuilderStatus {
	builder := model.BuilderStatus{
		Mode:   snapshot.Registration.Builder.Mode,
		Path:   snapshot.Registration.Builder.Path,
		Health: model.BuilderHealthy,
	}
	if len(snapshot.Slots) != 0 {
		builder.Mode = model.BuilderPool
		blocked := 0
		for _, slot := range snapshot.Slots {
			if slot.Block == nil {
				continue
			}
			blocked++
			builder.Health = model.BuilderDegraded
			builder.BlockReason = &slot.Block.Diagnostic
			if slot.Block.Shared {
				builder.Health = model.BuilderBlocked
				return builder
			}
		}
		if blocked == len(snapshot.Slots) {
			builder.Health = model.BuilderBlocked
		}
	} else if snapshot.Block != nil {
		builder.Health = model.BuilderBlocked
		builder.BlockReason = &snapshot.Block.Diagnostic
	} else if snapshot.DispatchHeld() {
		builder.Health = model.BuilderBlocked
		builder.BlockReason = &model.Diagnostic{
			Code: "pool_setup", Message: "Builder pool setup holds dispatch.",
			Hint: "Wait for setup to finish, or run xq recover after Git exits.",
		}
	}
	return builder
}

func readyToEdit(snapshot model.QueueSnapshot) bool {
	if !snapshot.Paused || snapshot.Maintenance != nil {
		return false
	}
	for _, slot := range snapshot.BuilderSlots() {
		if !slot.CheckoutVerified || slot.Block != nil || slot.Active != nil {
			return false
		}
	}
	return true
}

func toJobStatus(job model.Job, now time.Time) model.JobStatus {
	source := job.Request.Source
	status := model.JobStatus{
		ID:               model.JobReference(job.Sequence),
		Sequence:         job.Sequence,
		Isolated:         job.Request.Isolated,
		Phase:            job.Phase,
		Outcome:          job.Outcome,
		Commit:           source.Commit,
		Branch:           source.Branch,
		SourcePath:       source.Worktree,
		Argv:             job.Request.Argv,
		AdmittedAt:       job.AdmittedAt.UTC(),
		ClaimedAt:        utc(job.ClaimedAt),
		StartedAt:        utc(job.StartedAt),
		ExitedAt:         utc(job.ExitedAt),
		FinishedAt:       utc(job.FinishedAt),
		LastOutputAt:     utc(job.LastOutputAt),
		ExitCode:         job.ExitCode,
		Diagnostic:       job.Diagnostic,
		AssetDiagnostics: job.AssetDiagnostics,
	}

	queueEnd := now
	if job.ClaimedAt != nil {
		queueEnd = *job.ClaimedAt
	} else if job.FinishedAt != nil {
		queueEnd = *job.FinishedAt
	}
	status.QueueSeconds = elapsedSeconds(job.AdmittedAt, queueEnd)
	if job.StartedAt != nil {
		runEnd := now
		if job.ExitedAt != nil {
			runEnd = *job.ExitedAt
		}
		seconds := elapsedSeconds(*job.StartedAt, runEnd)
		status.RunSeconds = &seconds
	}
	return status
}

func utc(timestamp *time.Time) *time.Time {
	if timestamp == nil {
		return nil
	}
	converted := timestamp.UTC()
	return &converted
}

func elapsedSeconds(start, end time.Time) float64 {
	return max(0, end.Sub(start).Seconds())
}

func writeJobWithBuilder(out io.Writer, job model.JobStatus, snapshot model.QueueSnapshot) error {
	var text strings.Builder
	describeJob(&text, job)
	builders, _, held := poolStatus(snapshot)
	describeQueueBuilders(&text, toBuilderStatus(snapshot), builders, held)
	_, err := io.WriteString(out, text.String())
	return err
}

func describeJob(out *strings.Builder, job model.JobStatus) {
	state := string(job.Phase)
	if job.Outcome != "" {
		state = string(job.Outcome)
	}
	fmt.Fprintf(out, "Job %s %s (commit %s)", job.ID, state, job.Commit)
	if job.ExitCode != nil {
		fmt.Fprintf(out, ", exit code %d", *job.ExitCode)
	}
	fmt.Fprintf(out, ", queued %.3fs", job.QueueSeconds)
	if job.RunSeconds != nil {
		fmt.Fprintf(out, ", ran %.3fs", *job.RunSeconds)
	}
	branch := job.Branch
	if branch == "" {
		branch = "detached HEAD"
	}
	fmt.Fprintf(out, "\n  Source: %s (%s)\n  Argv: %q\n", job.SourcePath, branch, job.Argv)
	if job.LastOutputAt != nil {
		fmt.Fprintf(out, "  Last output: %s\n", job.LastOutputAt.Format(time.RFC3339Nano))
	}
	if job.Diagnostic != nil {
		describeDiagnostic(out, *job.Diagnostic)
	}
	for _, asset := range job.AssetDiagnostics {
		fmt.Fprintf(out, "  Asset %s (%s)\n", asset.Path, asset.ObjectID)
		describeDiagnostic(out, asset.Diagnostic)
	}
}

func describeBuilder(out *strings.Builder, builder model.BuilderStatus) {
	fmt.Fprintf(out, "Builder %s (%s) at %s\n", builder.Health, builder.Mode, builder.Path)
	if builder.BlockReason != nil {
		describeDiagnostic(out, *builder.BlockReason)
	}
}

func describeDiagnostic(out *strings.Builder, diagnostic model.Diagnostic) {
	fmt.Fprintf(out, "  %s\n", diagnostic.Message)
	if diagnostic.Hint != "" {
		fmt.Fprintf(out, "  %s\n", diagnostic.Hint)
	}
}
