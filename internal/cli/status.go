package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

func (q queue) writeStatus(out io.Writer, snapshot model.QueueSnapshot, job *model.Job, asJSON bool, historyLimit *int, now time.Time) error {
	labels := func(j *model.Job) model.JobLabels { return j.Request.Labels }
	if source, ok := q.store.(ports.JobLabelSource); ok {
		labels = source.JobLabelReader()
	}
	project := func(j *model.Job) model.JobStatus {
		entry := toJobStatus(*j, snapshot.Registration.Repository, now)
		entry.JobLabels = labels(j)
		return entry
	}
	if job != nil {
		status := project(job)
		if asJSON {
			_, status.RecheckToken = snapshot.JobRecheck(*job)
			return json.NewEncoder(out).Encode(model.SingleJobStatus{SchemaVersion: model.StatusSchemaVersion, Job: status})
		}
		return writeJobWithBuilder(out, status, snapshot)
	}

	status := toQueueStatus(snapshot, historyLimit, project)
	if asJSON {
		return json.NewEncoder(out).Encode(status)
	}
	var text strings.Builder
	describeQueueState(&text, status.DispatchState, status.Paused, status.ReadyToEdit)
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

func toQueueStatus(snapshot model.QueueSnapshot, historyLimit *int, project func(*model.Job) model.JobStatus) model.QueueStatus {
	snapshot = withRecheckHints(snapshot, "")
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
		QueueToken:     snapshot.DispatchToken(),
		GuardedAbort:   true,
		GuardedCancel:  true,
		SchemaVersion:  model.StatusSchemaVersion,
		Paused:         snapshot.Paused,
		DispatchState:  snapshot.DispatchState(),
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
		status.Jobs = append(status.Jobs, queueJobPreview(project(&snapshot.Jobs[i])))
	}
	return status
}

// Show which completed job is holding the checkout even when its history
// row was filtered out. Show the actionable command only alongside that
// job's source and commit. Keep the durable diagnostic and evidence intact.
func withRecheckHints(snapshot model.QueueSnapshot, reviewing string) model.QueueSnapshot {
	for i, slot := range snapshot.BuilderSlots() {
		if slot.Block == nil || slot.Block.Active == nil || slot.Block.Diagnostic.Code != "process_unverified" {
			continue
		}
		job := findStoredJob(snapshot, slot.Block.Active.JobID)
		if job == nil {
			continue
		}
		block := *slot.Block
		ref := model.JobReference(job.Sequence)
		// Older workers used the private launch marker next to the public
		// reference. Both identify the same job. Change only the display.
		if p := block.Active.Journal.Process; p != nil {
			old := fmt.Sprintf("process group %d of job %s", p.GroupID, job.ID)
			block.Diagnostic.Message = strings.Replace(block.Diagnostic.Message, old, fmt.Sprintf("process group %d for %s", p.GroupID, ref), 1)
		}
		if index, token := snapshot.JobRecheck(*job); index == i && token != "" {
			block.Diagnostic.Hint = fmt.Sprintf("Review xq status %s to recheck only that job's processes and checkout.", ref)
			if reviewing == ref {
				block.Diagnostic.Hint = fmt.Sprintf("Recheck this job's processes and checkout: xq recheck %s --if-block %s", ref, token)
			}
		}
		if len(snapshot.Slots) != 0 {
			snapshot.Slots = slices.Clone(snapshot.Slots)
			snapshot.Slots[i].Block = &block
		} else {
			snapshot.Block = &block
		}
	}
	return snapshot
}

// Bound both forms of legacy LFS error in aggregate status. Individual
// reports and the original snapshot retain the full message and records.
func queueJobPreview(entry model.JobStatus) model.JobStatus {
	const maxMessage = 4096 // Leave room for new workers' inline report notices.
	if entry.Diagnostic == nil && len(entry.AssetDiagnostics) == 0 {
		return entry
	}
	sample, notice := model.AssetDiagnosticPreview(entry.AssetDiagnostics)
	d := model.Diagnostic{Code: "asset_diagnostics"}
	if entry.Diagnostic != nil {
		d = *entry.Diagnostic
	}
	isAsset := strings.HasPrefix(d.Code, "asset_") || d.Code == "assets_missing"
	if notice == "" && (!isAsset || len(d.Message) <= maxMessage) {
		return entry
	}
	d.Message = strings.TrimSpace(model.AssetMessagePreview(d.Message, maxMessage) + " " + notice)
	d.Hint = strings.TrimSpace(d.Hint + " Run xq status " + entry.ID + " --json for all recorded asset diagnostics.")
	entry.Diagnostic, entry.AssetDiagnostics = &d, sample
	return entry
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

func describeQueueState(out *strings.Builder, dispatch model.DispatchState, paused, ready bool) {
	fmt.Fprintf(out, "Job dispatch: %s\nQueue paused: %t\nReady to edit: %t (manual builder edits only)\n", dispatch, paused, ready)
}

func toJobStatus(job model.Job, repo model.Repository, now time.Time) model.JobStatus {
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
		SourceMode:       job.Request.SourceMode,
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
	if source.WorkingDir != "." {
		status.WorkingDir = source.WorkingDir
	}

	// History has no controls. Avoid adding a token to every completed job
	// in large queue responses.
	if job.Outcome == "" {
		status.ControlToken = job.ControlToken(repo)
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
	snapshot = withRecheckHints(snapshot, job.ID)
	var text strings.Builder
	describeJob(&text, job)
	builders, _, held := poolStatus(snapshot)
	describeQueueBuilders(&text, toBuilderStatus(snapshot), builders, held)
	fmt.Fprintf(&text, "Job dispatch: %s\n", snapshot.DispatchState())
	_, err := io.WriteString(out, text.String())
	return err
}

func describeJob(out *strings.Builder, job model.JobStatus) {
	state := string(job.Phase)
	if job.Outcome != "" {
		state = string(job.Outcome)
	}
	input := "commit"
	if job.SourceMode == model.SourceSnapshot {
		input = "snapshot commit"
	}
	fmt.Fprintf(out, "Job %s %s (%s %s)", job.ID, state, input, job.Commit)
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
	fmt.Fprintln(out)
	if job.Title != "" {
		fmt.Fprintf(out, "  Title: %s\n", job.Title)
	}
	if job.BranchLabel != "" {
		fmt.Fprintf(out, "  Branch label: %s\n", job.BranchLabel)
	}
	if job.Description != "" {
		fmt.Fprintf(out, "  Description: %s\n", job.Description)
	}
	fmt.Fprintf(out, "  Source: %s (%s)\n", jobPath(job.SourcePath), branch)
	if job.WorkingDir != "" {
		fmt.Fprintf(out, "  Working directory: %s\n", jobPath(job.WorkingDir))
	}
	fmt.Fprintf(out, "  Argv: %q\n", job.Argv)
	if job.LastOutputAt != nil {
		fmt.Fprintf(out, "  Last output: %s\n", job.LastOutputAt.Format(time.RFC3339Nano))
	}
	if job.Diagnostic != nil {
		diagnostic := *job.Diagnostic
		if job.Outcome != "" {
			diagnostic.Message = "Recorded at completion: " + diagnostic.Message
		}
		describeDiagnostic(out, diagnostic)
	}
	for _, asset := range job.AssetDiagnostics {
		fmt.Fprintf(out, "  Asset %s (%s)\n", asset.Path, asset.ObjectID)
		describeDiagnostic(out, asset.Diagnostic)
	}
}

func jobPath(path string) string {
	if strings.IndexFunc(path, func(r rune) bool { return !strconv.IsPrint(r) }) >= 0 {
		return strconv.Quote(path)
	}
	return path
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
