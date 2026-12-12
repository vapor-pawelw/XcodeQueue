package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

var (
	errClientTimeout   = errors.New("client wait timeout")
	errJobUnsuccessful = errors.New("job ended unsuccessfully")
)

func findStoredJob(snapshot model.QueueSnapshot, id string) *model.Job {
	for i := range snapshot.Jobs {
		if snapshot.Jobs[i].ID == id {
			return &snapshot.Jobs[i]
		}
	}
	return nil
}

func resolveJob(snapshot model.QueueSnapshot, reference string) *model.Job {
	// Legacy CLI IDs have a random suffix. Recognize only the canonical
	// decimal form before falling back to an exact stored ID match.
	if number, ok := strings.CutPrefix(reference, "job-"); ok {
		sequence, err := strconv.ParseUint(number, 10, 64)
		if err == nil && sequence > 0 && strconv.FormatUint(sequence, 10) == number {
			for i := range snapshot.Jobs {
				if snapshot.Jobs[i].Sequence == sequence {
					return &snapshot.Jobs[i]
				}
			}
		}
	}
	return findStoredJob(snapshot, reference)
}

func hasQueuedJobs(snapshot model.QueueSnapshot) bool {
	for _, job := range snapshot.Jobs {
		if job.Phase == model.PhaseQueued {
			return true
		}
	}
	return false
}

func missingJob(id string) error {
	return fmt.Errorf("%w: %s. Run xq status to list jobs in this repository", ports.ErrJobNotFound, id)
}

func (c *CLI) tail(ctx context.Context, q queue, job *model.Job, lines int, out io.Writer) error {
	output, err := c.logs.Tail(ctx, ports.LogLocation{StateDir: q.reg.Repository.StateDir, JobID: job.ID}, lines)
	if errors.Is(err, ports.ErrLogUnavailable) {
		return fmt.Errorf("%w. Check xq status %s for the job phase and diagnostics", err, model.JobReference(job.Sequence))
	}
	if err != nil {
		return err
	}
	_, err = out.Write(output)
	return err
}

func (c *CLI) wait(ctx context.Context, q queue, snapshot model.QueueSnapshot, job *model.Job, out io.Writer) error {
	id, reference := job.ID, model.JobReference(job.Sequence)
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if job.Outcome != "" {
			c.inspectSlots(ctx, &snapshot)
			if err := writeJobWithBuilder(out, toJobStatus(*job, q.reg.Repository, c.now()), snapshot); err != nil {
				return err
			}
			if job.Outcome != model.OutcomeSucceeded {
				return errJobUnsuccessful
			}
			return nil
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
		var err error
		snapshot, err = q.snapshot(ctx)
		if err != nil {
			return err
		}
		job = findStoredJob(snapshot, id)
		if job == nil {
			return missingJob(reference)
		}
	}
}

func (c *CLI) cancel(ctx context.Context, q queue, selected *model.Job, cmd *command, out, stderr io.Writer) error {
	id, reference := selected.ID, model.JobReference(selected.Sequence)
	target := ports.JobTarget{ID: id, ControlToken: cmd.ifJob}
	job, err := q.store.CancelGuarded(ctx, target, cmd.ifQueued, c.now())
	if errors.Is(err, ports.ErrJobNotFound) {
		return missingJob(reference)
	}
	if errors.Is(err, ports.ErrJobNotQueued) {
		return fmt.Errorf("%s is no longer queued. No cancellation was sent. Check xq status %s", reference, reference)
	}
	if err != nil {
		return err
	}
	if job.Outcome == "" {
		_, err = fmt.Fprintf(out, "Cancellation requested for %s.\n", reference)
		return err
	}

	// Only release a pin for a cancellation before the worker claimed the
	// job. The worker owns finalization and recovery of claimed jobs.
	if job.Outcome == model.OutcomeCancelled && job.ClaimedAt == nil && job.CancelRequestedAt != nil {
		cleanupCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer stop()
		if err := c.repository.Unpin(cleanupCtx, q.reg.Repository, id, job.Request.Source.Commit); err != nil {
			fmt.Fprintf(stderr, "Could not release the cancelled job ref for %s: %v\n", reference, err)
		}
	}
	_, err = fmt.Fprintf(out, "Job %s %s.\n", reference, job.Outcome)
	return err
}

func (c *CLI) pause(ctx context.Context, q queue, snapshot model.QueueSnapshot, cmd *command, out io.Writer) error {
	var id string
	var err error
	if cmd.ifActive != "" {
		job := resolveJob(snapshot, cmd.ifActive)
		if job == nil {
			return missingJob(cmd.ifActive)
		}
		target := ports.JobTarget{ID: job.ID, ControlToken: cmd.ifJob}
		id, err = q.store.PauseIfActive(ctx, target, c.now())
	} else if cmd.ifQueue != "" {
		err = q.store.SetPausedIfQueue(ctx, true, cmd.ifQueue)
	} else {
		id, err = q.store.Pause(ctx, cmd.abort, c.now())
	}
	if err != nil {
		return err
	}
	if id == "" {
		_, err := fmt.Fprintln(out, "Queue paused.")
		return err
	}

	job := findStoredJob(snapshot, id)
	if job == nil {
		// The active job may have been admitted after the initial snapshot.
		snapshot, err = q.snapshot(ctx)
		if err != nil {
			return fmt.Errorf("queue paused and cancellation requested, but the job reference could not be read: %w", err)
		}
		job = findStoredJob(snapshot, id)
		if job == nil {
			return fmt.Errorf("queue paused and cancellation requested, but the job is missing from history: %w", ports.ErrInvalidState)
		}
	}
	_, err = fmt.Fprintf(out, "Queue paused. Cancellation requested for %s.\n", model.JobReference(job.Sequence))
	return err
}
