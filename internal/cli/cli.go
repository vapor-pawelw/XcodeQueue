// Package cli handles the core xq commands through repository, store, worker,
// and log ports. The executable supplies their implementations.
package cli

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

// CLI is the composed set of core xq handlers.
type CLI struct {
	repository  ports.Repository
	openStore   func(stateDir string) (ports.Store, error)
	worker      ports.Worker
	logs        ports.Logs
	now         func() time.Time
	candidateID func() string
}

// New binds the handlers to their ports. The factory opens a store for the
// state directory supplied by the selected repository's registration.
func New(repo ports.Repository, openStore func(string) (ports.Store, error), worker ports.Worker, logs ports.Logs) *CLI {
	return &CLI{
		repository: repo,
		openStore:  openStore,
		worker:     worker,
		logs:       logs,
		now:        time.Now,
		candidateID: func() string {
			return "job-" + rand.Text()
		},
	}
}

// Run uses cwd to select the queue. Args starts with the subcommand. It
// returns 0 for success or accepted control, 1 for an operational error or
// unsuccessful terminal outcome, 2 for invalid usage, and 124 for a client
// wait timeout.
func (c *CLI) Run(ctx context.Context, cwd string, args []string, stdout, stderr io.Writer) int {
	if code, handled := WriteHelp(args, stdout, stderr); handled {
		return code
	}

	cmd, err := parse(args)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if cmd.name == "wait" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, cmd.timeout, errClientTimeout)
		defer cancel()
	}

	err = c.execute(ctx, cwd, &cmd, stdout, stderr)
	switch {
	case err == nil:
		return 0
	case errors.Is(err, errJobUnsuccessful), errors.Is(err, errIncompleteLog):
		return 1
	case errors.Is(context.Cause(ctx), errClientTimeout) && errors.Is(err, context.DeadlineExceeded):
		fmt.Fprintf(stderr, "Timed out waiting for job %s after %s. Check it with xq status %s or wait again.\n",
			cmd.jobRef, cmd.timeout, cmd.jobRef)
		return 124
	default:
		fmt.Fprintf(stderr, "xq %s: %v\n", cmd.name, err)
		return 1
	}
}

type queue struct {
	reg   model.Registration
	store ports.Store
}

func (q queue) snapshot(ctx context.Context) (model.QueueSnapshot, error) {
	snapshot, err := q.store.Snapshot(ctx)
	if err != nil {
		return model.QueueSnapshot{}, err
	}
	if snapshot.Registration != q.reg {
		return model.QueueSnapshot{}, fmt.Errorf("%w: state at %q differs from the builder registration. Inspect both before retrying",
			ports.ErrRegistrationConflict, q.reg.Repository.StateDir)
	}
	return snapshot, nil
}

func (c *CLI) registeredQueue(ctx context.Context, loc model.Location) (queue, error) {
	read := c.repository.Registration
	poolRepo, supportsPool := c.repository.(ports.PoolRepository)
	if supportsPool {
		read = poolRepo.ReadRegistration
	}
	reg, err := read(ctx, loc.Repository)
	if errors.Is(err, ports.ErrUnregistered) {
		return queue{}, fmt.Errorf("%w. Run xq init in this repository", err)
	}
	if err != nil {
		return queue{}, err
	}
	state, err := c.openStore(reg.Repository.StateDir)
	if err != nil {
		return queue{}, err
	}
	return queue{reg: reg, store: state}, nil
}

func (c *CLI) execute(ctx context.Context, cwd string, cmd *command, stdout, stderr io.Writer) error {
	loc, err := c.repository.Discover(ctx, cwd)
	if errors.Is(err, ports.ErrNotRepository) {
		err = fmt.Errorf("%w. Run this command from a Git working directory", err)
	}
	if cmd.name == "doctor" {
		if cmd.jobRef != "" {
			if err != nil {
				return errors.New("cannot identify the Git repository for this report")
			}
			return c.bazelDoctor(ctx, loc, cmd, stdout)
		}
		return c.doctor(ctx, loc, err, cmd.json, stdout)
	}
	if err != nil {
		return err
	}
	if cmd.name == "init" {
		return c.init(ctx, loc, cmd, stdout)
	}

	q, err := c.registeredQueue(ctx, loc)
	if err != nil {
		return err
	}
	inspect := cmd.freshWorker || cmd.name == "status" && (cmd.jobRef == "" || !cmd.json)
	snapshot, err := c.currentSnapshot(ctx, q, cmd.name, inspect)
	if err != nil {
		return err
	}

	var job *model.Job
	if cmd.jobRef != "" {
		job = resolveJob(snapshot, cmd.jobRef)
		if job == nil {
			return missingJob(cmd.jobRef)
		}
		cmd.jobRef = model.JobReference(job.Sequence)
	}

	switch cmd.name {
	case "run":
		if cmd.request.Isolated && len(snapshot.Slots) == 0 {
			return errors.New("--isolated requires a builder pool; see xq init --builder-pool")
		}
		return c.submit(ctx, q, snapshot, loc, cmd, stdout, stderr)
	case "status":
		return q.writeStatus(stdout, snapshot, job, cmd.json, cmd.historyLimit, c.now())
	case "logs":
		if cmd.follow {
			return c.followLogs(ctx, q, job, cmd.tail, stdout, stderr)
		}
		return c.tail(ctx, q, job, cmd.tail, stdout)
	case "wait":
		return c.wait(ctx, q, snapshot, job, stdout)
	case "cancel":
		return c.cancel(ctx, q, job, cmd, stdout, stderr)
	case "pause":
		return c.pause(ctx, q, snapshot, cmd, stdout)
	case "resume":
		if cmd.freshWorker {
			// Check the live builder and checkout locks before asking a
			// deadline worker to yield. The runner rechecks at handoff.
			if !snapshot.PausedAndIdle() {
				return errors.New("use xq pause and wait for Ready to edit before resuming with --fresh-worker. Check xq doctor if the builder is blocked")
			}
			r, ok := c.worker.(interface {
				ResumeFresh(context.Context, model.Registration, string) error
			})
			if !ok {
				return errors.New("this worker does not support a fresh resume")
			}
			token := cmd.ifQueue
			if token == "" {
				token = snapshot.DispatchToken()
			}
			if err := r.ResumeFresh(ctx, q.reg, token); err != nil {
				return err
			}
			_, err = fmt.Fprintln(stdout, "Queue resumed. Check xq status for existing jobs before resubmitting.")
			return err
		}
		var resumeErr error
		if cmd.ifQueue != "" {
			resumeErr = q.store.SetPausedIfQueue(ctx, false, cmd.ifQueue)
		} else {
			resumeErr = q.store.Resume(ctx)
		}
		if resumeErr != nil {
			return resumeErr
		}
		// A job admitted since the first read may have seen its worker exit
		// while paused. Admissions after this read arrange their own activation.
		resumed, err := q.snapshot(ctx)
		if err != nil {
			return fmt.Errorf("queue was resumed. Could not check for work: %w. Retry with xq resume", err)
		}
		// Leave an idle, healthy queue to the next submitter's environment.
		// Even without waiting jobs a lease may need orphan recovery.
		activate := resumed.Maintenance != nil || hasQueuedJobs(resumed)
		for _, slot := range resumed.BuilderSlots() {
			if slot.Active != nil || slot.Block != nil || !slot.CheckoutVerified {
				activate = true
				break
			}
		}
		if activate {
			if err := c.worker.Activate(ctx, q.reg); err != nil {
				return fmt.Errorf("queue was resumed. Worker activation failed: %w. Retry with xq resume", err)
			}
		}
		_, err = fmt.Fprintln(stdout, "Queue resumed.")
		return err
	case "recheck":
		worker, ok := c.worker.(interface {
			Recheck(context.Context, model.Registration, string, string, ports.BazelLocation) error
		})
		if !ok {
			return errors.New("this worker does not support job rechecks")
		}
		if _, token := snapshot.JobRecheck(*job); token == "" || token != cmd.ifBlock {
			return ineligibleProcessBlock(snapshot, *job)
		}
		if cmd.bazelLocation.Provided() && job.Diagnostic.Code != model.DiagToolUnverified &&
			job.Outcome != model.OutcomeFailed {
			return errors.New("Bazel location options require a post-cleanup Bazel block or a failed job with recorded Bazel activity")
		}
		if err := worker.Recheck(ctx, q.reg, job.ID, cmd.ifBlock, cmd.bazelLocation); err != nil {
			return c.recheckFailure(ctx, q, cmd, err)
		}
		_, err := fmt.Fprintf(stdout, "Verified processes and restored the builder for %s.\n", cmd.jobRef)
		return err
	case "recover":
		if err := c.worker.Recover(ctx, q.reg); err != nil {
			return err
		}
		snapshot, err = q.snapshot(ctx)
		if err != nil {
			return fmt.Errorf("recovery checks passed but could not read the queue for dispatch: %w", err)
		}
		// Admissions during recovery may need a timer even while paused.
		var queued, deadline bool
		for i := range snapshot.Jobs {
			job := &snapshot.Jobs[i]
			if job.Phase != model.PhaseQueued {
				continue
			}
			queued = true
			if job.Request.WaitTimeout > 0 {
				deadline = true
				break
			}
		}
		if deadline || queued && !snapshot.Paused {
			if err := c.worker.Activate(ctx, q.reg); err != nil {
				if deadline {
					return fmt.Errorf("worker activation failed for a queued wait timeout: %w. Retry with xq recover", err)
				}
				fmt.Fprintf(stderr, "Recovery checks passed. Worker activation failed: %v. Run xq resume when ready to dispatch.\n", err)
			}
		}
		_, err := fmt.Fprintln(stdout, "Recovery checks passed.")
		return err
	default:
		return fmt.Errorf("unknown command %q", cmd.name)
	}
}

func (c *CLI) init(ctx context.Context, loc model.Location, cmd *command, out io.Writer) error {
	state, err := c.openStore(loc.Repository.StateDir)
	if err != nil {
		return err
	}
	var enable func(model.Registration) error
	if cmd.pool {
		setup, ok := c.worker.(interface {
			EnablePool(context.Context, model.Registration, ports.PoolCondition) error
		})
		if !ok {
			return errors.New("this worker does not support a builder pool")
		}
		enable = func(reg model.Registration) error { return setup.EnablePool(ctx, reg, cmd.poolIf) }
	}
	var reg model.Registration
	if cmd.poolIf != "" {
		repo, ok := c.repository.(ports.PoolRepository)
		if !ok {
			return errors.New("this repository does not support conditional builder pool setup")
		}
		reg, err = repo.SetupPoolIf(ctx, loc.Repository, cmd.poolIf, state, enable)
		if err != nil {
			return fmt.Errorf("--%s: %w. Check xq doctor and xq status before retrying setup", cmd.poolIf, err)
		}
	} else {
		mode := model.BuilderDedicated
		if cmd.main {
			mode = model.BuilderMain
		}
		reg, err = c.repository.Setup(ctx, loc.Repository, mode)
		if err != nil {
			return err
		}
		if err := state.Initialize(ctx, reg); err != nil {
			return err
		}
		if cmd.pool {
			if err := enable(reg); err != nil {
				return err
			}
		}
	}
	snapshot, err := state.Snapshot(ctx)
	if err != nil {
		return err
	}
	if cmd.pool && (snapshot.Registration != reg || len(snapshot.Slots) != model.PoolSize) {
		return errors.New("could not confirm the requested builder pool. Run xq doctor and check xq status")
	}
	if len(snapshot.Slots) != 0 {
		_, err = fmt.Fprintf(out, "Registered dedicated builder pool\n  %s\n  %s\nQueue state at %s\n",
			reg.PoolBuilder(0).Path, reg.PoolBuilder(1).Path, reg.Repository.StateDir)
		return err
	}
	_, err = fmt.Fprintf(out, "Registered %s builder at %s\nQueue state at %s\n", reg.Builder.Mode, reg.Builder.Path, reg.Repository.StateDir)
	return err
}
