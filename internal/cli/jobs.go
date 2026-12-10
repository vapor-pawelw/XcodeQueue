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

var (
	errClientTimeout   = errors.New("client wait timeout")
	errJobUnsuccessful = errors.New("job ended unsuccessfully")
)

func findJob(snapshot model.QueueSnapshot, id string) *model.Job {
	for i := range snapshot.Jobs {
		if snapshot.Jobs[i].ID == id {
			return &snapshot.Jobs[i]
		}
	}
	return nil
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

func (c *CLI) tail(ctx context.Context, q queue, snapshot model.QueueSnapshot, id string, lines int, out io.Writer) error {
	if findJob(snapshot, id) == nil {
		return missingJob(id)
	}
	output, err := c.logs.Tail(ctx, ports.LogLocation{StateDir: q.reg.Repository.StateDir, JobID: id}, lines)
	if errors.Is(err, ports.ErrLogUnavailable) {
		return fmt.Errorf("%w. Check xq status %s for the job phase and diagnostics", err, id)
	}
	if err != nil {
		return err
	}
	_, err = out.Write(output)
	return err
}

func (c *CLI) wait(ctx context.Context, q queue, snapshot model.QueueSnapshot, id string, out io.Writer) error {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		job := findJob(snapshot, id)
		if job == nil {
			return missingJob(id)
		}
		if job.Outcome != "" {
			if err := writeJobWithBuilder(out, toJobStatus(*job, c.now()), snapshot); err != nil {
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
	}
}

func (c *CLI) cancel(ctx context.Context, q queue, id string, out, stderr io.Writer) error {
	job, err := q.store.Cancel(ctx, id, c.now())
	if errors.Is(err, ports.ErrJobNotFound) {
		return missingJob(id)
	}
	if err != nil {
		return err
	}
	if job.Outcome == "" {
		_, err = fmt.Fprintf(out, "Cancellation requested for %s.\n", id)
		return err
	}

	// Only release a pin for a cancellation before the worker claimed the
	// job. The worker owns finalization and recovery of claimed jobs.
	if job.Outcome == model.OutcomeCancelled && job.ClaimedAt == nil && job.CancelRequestedAt != nil {
		cleanupCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer stop()
		if err := c.repository.Unpin(cleanupCtx, q.reg.Repository, id, job.Request.Source.Commit); err != nil {
			fmt.Fprintf(stderr, "Could not release the cancelled job ref for %s: %v\n", id, err)
		}
	}
	_, err = fmt.Fprintf(out, "Job %s %s.\n", id, job.Outcome)
	return err
}
