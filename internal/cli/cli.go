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

	err = c.execute(ctx, cwd, cmd, stdout, stderr)
	switch {
	case err == nil:
		return 0
	case errors.Is(err, errJobUnsuccessful):
		return 1
	case errors.Is(context.Cause(ctx), errClientTimeout) && errors.Is(err, context.DeadlineExceeded):
		fmt.Fprintf(stderr, "Timed out waiting for job %s after %s. Check it with xq status %s or wait again.\n",
			cmd.jobID, cmd.timeout, cmd.jobID)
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
	reg, err := c.repository.Registration(ctx, loc.Repository)
	if errors.Is(err, ports.ErrUnregistered) {
		return queue{}, fmt.Errorf("%w. Run xq init in this repository", err)
	}
	if err != nil {
		return queue{}, err
	}
	state, err := c.openStore(reg.Repository.StateDir)
	return queue{reg: reg, store: state}, err
}

func (c *CLI) execute(ctx context.Context, cwd string, cmd command, stdout, stderr io.Writer) error {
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
		return c.init(ctx, loc, cmd.main, stdout)
	}

	q, err := c.registeredQueue(ctx, loc)
	if err != nil {
		return err
	}
	snapshot, err := q.snapshot(ctx)
	if err != nil {
		return err
	}

	switch cmd.name {
	case "run":
		return c.submit(ctx, q, snapshot, loc, cmd.request, stdout, stderr)
	case "status":
		return writeStatus(stdout, snapshot, cmd.jobID, cmd.json, c.now())
	case "logs":
		return c.tail(ctx, q, snapshot, cmd.jobID, cmd.tail, stdout)
	case "wait":
		return c.wait(ctx, q, snapshot, cmd.jobID, stdout)
	case "cancel":
		return c.cancel(ctx, q, cmd.jobID, stdout, stderr)
	case "pause":
		id, err := q.store.Pause(ctx, cmd.abort, c.now())
		if err != nil {
			return err
		}
		if id != "" {
			_, err = fmt.Fprintf(stdout, "Queue paused. Cancellation requested for %s.\n", id)
		} else {
			_, err = fmt.Fprintln(stdout, "Queue paused.")
		}
		return err
	case "resume":
		if err := q.store.Resume(ctx); err != nil {
			return err
		}
		if err := c.worker.Activate(ctx, q.reg); err != nil {
			fmt.Fprintf(stderr, "Queue resumed. Worker activation failed: %v. Retry with xq resume.\n", err)
		}
		_, err := fmt.Fprintln(stdout, "Queue resumed.")
		return err
	case "recover":
		if err := c.worker.Recover(ctx, q.reg); err != nil {
			return err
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

func (c *CLI) init(ctx context.Context, loc model.Location, main bool, out io.Writer) error {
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
	_, err = fmt.Fprintf(out, "Registered %s builder at %s\nQueue state at %s\n", reg.Builder.Mode, reg.Builder.Path, reg.Repository.StateDir)
	return err
}
