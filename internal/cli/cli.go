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
	if len(args) == 1 && (args[0] == "help" || args[0] == "--help" || args[0] == "-h") {
		if _, err := fmt.Fprintln(stdout, usage); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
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
	case errors.Is(err, errJobUnsuccessful):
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

// registeredQueue returns a snapshot current at the end of Git verification.
// On error, a populated queue tells doctor that registration was verified
// and only the state read failed.
// Later reads through q.snapshot always load fresh state.
func (c *CLI) registeredQueue(ctx context.Context, loc model.Location, inspectPool bool) (queue, model.QueueSnapshot, error) {
	read := c.repository.Registration
	poolRepo, supportsPool := c.repository.(ports.PoolRepository)
	if supportsPool {
		read = poolRepo.ReadRegistration
	}
	reg, err := read(ctx, loc.Repository)
	if errors.Is(err, ports.ErrUnregistered) {
		return queue{}, model.QueueSnapshot{}, fmt.Errorf("%w. Run xq init in this repository", err)
	}
	if err != nil {
		return queue{}, model.QueueSnapshot{}, err
	}
	state, err := c.openStore(reg.Repository.StateDir)
	if err != nil {
		return queue{}, model.QueueSnapshot{}, err
	}
	q := queue{reg: reg, store: state}
	revision := observeRevision(state)
	if revision.file != nil {
		defer revision.file.Close()
	}
	snapshot, err := q.snapshot(ctx)
	if supportsPool {
		if err != nil && !errors.Is(err, ports.ErrStateMissing) {
			return queue{}, model.QueueSnapshot{}, err
		}
		// A single builder still needs worktree verification, even if the
		// queue is missing. Pool slots are checked independently.
		if len(snapshot.Slots) == 0 {
			verified, verifyErr := c.repository.Registration(ctx, loc.Repository)
			if verifyErr != nil {
				return queue{}, model.QueueSnapshot{}, verifyErr
			}
			if verified != reg {
				return queue{}, model.QueueSnapshot{}, fmt.Errorf("%w: builder registration changed while reading queue state", ports.ErrRegistrationConflict)
			}
			if !revision.current() {
				snapshot, err = q.snapshot(ctx)
			}
		}
	}
	if inspectPool && len(snapshot.Slots) != 0 {
		checked := make(slotChecks)
		for err == nil && checked.inspect(ctx, c, &snapshot) && !revision.current() {
			snapshot, err = q.snapshot(ctx)
		}
	}
	return q, snapshot, err
}

func (c *CLI) execute(ctx context.Context, cwd string, cmd *command, stdout, stderr io.Writer) error {
	loc, err := c.repository.Discover(ctx, cwd)
	if errors.Is(err, ports.ErrNotRepository) {
		err = fmt.Errorf("%w. Run this command from a Git working directory", err)
	}
	if cmd.name == "doctor" {
		return c.doctor(ctx, loc, err, cmd.json, stdout)
	}
	if err != nil {
		return err
	}
	if cmd.name == "init" {
		return c.init(ctx, loc, cmd.main, cmd.pool, stdout)
	}

	inspectPool := cmd.name == "status" && (cmd.jobRef == "" || !cmd.json)
	q, snapshot, err := c.registeredQueue(ctx, loc, inspectPool)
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
		return writeStatus(stdout, snapshot, job, cmd.json, cmd.historyLimit, c.now())
	case "logs":
		return c.tail(ctx, q, job, cmd.tail, stdout)
	case "wait":
		return c.wait(ctx, q, snapshot, job, stdout)
	case "cancel":
		return c.cancel(ctx, q, job, stdout, stderr)
	case "pause":
		return c.pause(ctx, q, snapshot, cmd.abort, cmd.ifActive, stdout)
	case "resume":
		if err := q.store.Resume(ctx); err != nil {
			return err
		}
		if err := c.worker.Activate(ctx, q.reg); err != nil {
			return fmt.Errorf("queue was resumed. Worker activation failed: %w. Retry with xq resume", err)
		}
		_, err := fmt.Fprintln(stdout, "Queue resumed.")
		return err
	case "recover":
		if err := c.worker.Recover(ctx, q.reg); err != nil {
			return err
		}
		// Admission or pause can change while the worker verifies recovery.
		snapshot, err = q.snapshot(ctx)
		if err != nil {
			return fmt.Errorf("recovery checks passed but could not read the queue for dispatch: %w", err)
		}
		if !snapshot.Paused && hasQueuedJobs(snapshot) {
			if err := c.worker.Activate(ctx, q.reg); err != nil {
				fmt.Fprintf(stderr, "Recovery checks passed. Worker activation failed: %v. Run xq resume when ready to dispatch.\n", err)
			}
		}
		_, err := fmt.Fprintln(stdout, "Recovery checks passed.")
		return err
	default:
		return fmt.Errorf("unknown command %q", cmd.name)
	}
}

func (c *CLI) init(ctx context.Context, loc model.Location, main, pool bool, out io.Writer) error {
	mode := model.BuilderDedicated
	if main {
		mode = model.BuilderMain
	}
	reg, err := c.repository.Setup(ctx, loc.Repository, mode)
	if err != nil {
		return err
	}
	state, err := c.openStore(reg.Repository.StateDir)
	if err != nil {
		return err
	}
	if err := state.Initialize(ctx, reg); err != nil {
		return err
	}
	if pool {
		setup, ok := c.worker.(interface {
			EnablePool(context.Context, model.Registration) error
		})
		if !ok {
			return errors.New("this worker does not support a builder pool")
		}
		if err := setup.EnablePool(ctx, reg); err != nil {
			return err
		}
	}
	snapshot, err := state.Snapshot(ctx)
	if err != nil {
		return err
	}
	if len(snapshot.Slots) != 0 {
		_, err = fmt.Fprintf(out, "Registered dedicated builder pool\n  %s\n  %s\nQueue state at %s\n",
			reg.PoolBuilder(0).Path, reg.PoolBuilder(1).Path, reg.Repository.StateDir)
		return err
	}
	_, err = fmt.Fprintf(out, "Registered %s builder at %s\nQueue state at %s\n", reg.Builder.Mode, reg.Builder.Path, reg.Repository.StateDir)
	return err
}
