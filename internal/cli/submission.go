package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

func (c *CLI) submit(ctx context.Context, q queue, snapshot model.QueueSnapshot, loc model.Location, cmd *command, out, stderr io.Writer) error {
	var selection model.SourceSelection
	var err error
	if cmd.capture {
		if snapshot.IsBuilderWorktree(loc.Worktree) {
			return ports.ErrSnapshotSourceBuilder
		}
		builder := q.reg.Builder
		for i, slot := range snapshot.Slots {
			if slot.CheckoutVerified {
				builder = q.reg.PoolBuilder(i)
				break
			}
		}
		selection, err = c.repository.ResolveSnapshot(ctx, loc, builder, cmd.includes)
	} else {
		selection, err = c.repository.ResolveSource(ctx, loc)
	}
	if err != nil {
		return err
	}
	request := cmd.request
	request.Source = selection.Source
	if cmd.capture {
		request.SourceMode = model.SourceSnapshot
	}
	id := c.candidateID()
	if findStoredJob(snapshot, id) != nil {
		return fmt.Errorf("%w: %s. Retry the submission to generate a new job ID", ports.ErrJobIDConflict, id)
	}
	if err := c.repository.Pin(ctx, q.reg.Repository, id, request.Source.Commit); err != nil {
		return fmt.Errorf("pin commit %s for %s: %w", request.Source.Commit, id, err)
	}

	var admission ports.Admission
	write := func(ctx context.Context) error {
		var err error
		admission, err = q.store.Enqueue(ctx, id, request, c.now())
		return err
	}
	var activationErr error
	upgrade := cmd.capture && !snapshot.HasSnapshots()
	if upgrade {
		upgrader, ok := c.worker.(ports.StateUpgrader)
		if !ok {
			err = errors.New("worker does not support upgrading queue state for snapshots")
		} else {
			activationErr, err = upgrader.UpgradeState(ctx, q.reg, write)
		}
	} else {
		err = write(ctx)
	}
	switch {
	case errors.Is(err, ports.ErrCommitUncertain):
		if activationErr != nil {
			fmt.Fprintf(stderr, "Worker activation after the uncertain write failed: %v. Run xq resume with the upgraded binary.\n", activationErr)
		}
		if request.RequestID != "" {
			return fmt.Errorf("admission of %s is uncertain: %w. Repeat the same submission with --request-id %q", id, err, request.RequestID)
		}
		return fmt.Errorf("admission of %s is uncertain: %w. Check xq status %s before resubmitting", id, err, id)
	case errors.Is(err, ports.ErrJobIDConflict):
		// Pin is idempotent for a matching commit, so the existing job may
		// own this ref even though Pin succeeded.
		return fmt.Errorf("%w. Retry the submission to generate a new job ID", err)
	case err != nil:
		c.releaseUnusedPin(ctx, q, id, request.Source.Commit, stderr)
		if errors.Is(err, ports.ErrRequestConflict) {
			return fmt.Errorf("%w: %q. Use a different --request-id for different input", ports.ErrRequestConflict, request.RequestID)
		}
		return err
	case !admission.Created && admission.Job.ID != id:
		c.releaseUnusedPin(ctx, q, id, request.Source.Commit, stderr)
	}

	job := admission.Job
	reference := model.JobReference(job.Sequence)
	_, writeErr := fmt.Fprintln(out, reference)
	fmt.Fprintf(stderr, "Selected commit %s\n", job.Request.Source.Commit)
	if cmd.capture && selection.HasExcluded {
		fmt.Fprintln(stderr, "Other untracked files were excluded from the snapshot.")
	} else if selection.HasExcluded {
		fmt.Fprintln(stderr, "Uncommitted changes were excluded.")
	}
	if job.Outcome == "" {
		if !upgrade {
			activationErr = c.worker.Activate(ctx, q.reg)
		}
		if activationErr != nil {
			return fmt.Errorf("job %s was admitted. Worker activation failed: %w. Run xq resume when ready to dispatch", reference, activationErr)
		}
	}
	return writeErr
}

func (c *CLI) releaseUnusedPin(ctx context.Context, q queue, id, commit string, stderr io.Writer) {
	// Cleanup is best effort even if the submitting client was interrupted.
	// Inspect durable history before deleting a pin because request replay
	// can take precedence over a candidate collision in Enqueue.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	snapshot, err := q.snapshot(ctx)
	if err == nil && findStoredJob(snapshot, id) == nil {
		err = c.repository.Unpin(ctx, q.reg.Repository, id, commit)
	}
	if err != nil {
		fmt.Fprintf(stderr, "Could not release the candidate ref for %s: %v\n", id, err)
	}
}
