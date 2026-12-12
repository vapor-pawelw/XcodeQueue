package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// A gap is reported on stderr when it happens. Finish draining the job and
// give CI a failing reader exit code without printing the warning twice.
var errIncompleteLog = errors.New("incomplete job log")

func (c *CLI) followLogs(ctx context.Context, q queue, job *model.Job, lines int, out, stderr io.Writer) error {
	logs, ok := c.logs.(ports.LogFollower)
	if !ok {
		return errors.New("this log reader does not support --follow")
	}
	id, reference := job.ID, model.JobReference(job.Sequence)
	stream, err := logs.Follow(ports.LogLocation{StateDir: q.reg.Repository.StateDir, JobID: id}, lines)
	if err != nil {
		return err
	}
	defer stream.Close()

	// File stats are cheap. Back off when idle, and read the full queue
	// independently of output rate. Snapshot releases its lock before Drain.
	const idle = 200 * time.Millisecond
	delay := idle
	poll := time.NewTimer(delay)
	defer poll.Stop()
	state := time.NewTicker(500 * time.Millisecond)
	defer state.Stop()
	var check logStateCheck
	var result error
	for {
		n, err := stream.Drain(ctx, out)
		switch {
		case errors.Is(err, ports.ErrLogUnavailable):
			// A job may finish before launch, e.g. queued cancellation.
			if job.Outcome != "" && job.StartedAt != nil {
				return fmt.Errorf("%w. Check xq status %s for diagnostics", err, reference)
			}
		case errors.Is(err, ports.ErrLogGap):
			if result == nil {
				if _, err := fmt.Fprintf(stderr, "xq logs: %s: %v. Continuing with retained output.\n", reference, err); err != nil {
					return err
				}
				result = errIncompleteLog
			}
		case err != nil:
			return err
		}
		// The worker closes the log before publishing the outcome. Always
		// drain *after* observing it, including a partial final line.
		if job.Outcome != "" {
			return result
		}
		if n > 0 {
			delay = 25 * time.Millisecond
		} else {
			delay = min(2*delay, idle)
		}
		poll.Reset(delay)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-poll.C:
			continue
		case now := <-state.C:
			if !check.due(q.store, now) {
				continue
			}
		}
		snapshot, err := q.snapshot(ctx)
		if err != nil {
			return err
		}
		job = findStoredJob(snapshot, id)
		if job == nil {
			return missingJob(reference)
		}
	}
}

// The file store commits by atomic replacement. Stat before Snapshot so
// a concurrent commit can cause one extra read but cannot be skipped.
// Periodically revalidate even unchanged metadata in case of inode reuse.
type logStateCheck struct {
	last os.FileInfo
	read time.Time
}

func (c *logStateCheck) due(store ports.Store, now time.Time) bool {
	files, ok := store.(interface{ StatePath() string })
	if !ok {
		return true
	}
	info, err := os.Lstat(files.StatePath())
	if err == nil && c.last != nil && now.Sub(c.read) < 30*time.Second &&
		os.SameFile(c.last, info) && c.last.ModTime().Equal(info.ModTime()) && c.last.Size() == info.Size() {
		return false
	}
	c.last, c.read = info, now
	return true
}
