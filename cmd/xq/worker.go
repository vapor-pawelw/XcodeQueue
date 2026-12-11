package main

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"xcodequeue/internal/assets"
	"xcodequeue/internal/checkout"
	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
	"xcodequeue/internal/runner"
)

func newRunner(repo ports.Repository, supervisor ports.Process, opts runner.Options) (*runner.Runner, error) {
	return runner.New(runner.Deps{
		Repository: repo,
		OpenStore:  openStore,
		Checkout:   checkout.New(),
		Assets:     assets.Materializer{},
		Process:    supervisor,
		Spawner: runner.ExecSpawner{
			Command: func(reg model.Registration) (string, []string, error) {
				exe, err := os.Executable()
				return exe, []string{workerCommand, reg.Repository.StateDir}, err
			},
		},
	}, opts)
}

// configureWorker reads fixture settings only in the detached worker.
func configureWorker(opts *runner.Options) error {
	if dir := os.Getenv("XQ_TEST_BARRIER_DIR"); dir != "" {
		if !filepath.IsAbs(dir) {
			return fmt.Errorf("XQ_TEST_BARRIER_DIR must be an absolute path")
		}
		opts.Checkpoint = runner.BarrierCheckpoint(dir)
	}
	for _, setting := range []struct {
		env string
		dst *time.Duration
	}{
		{"XQ_TEST_POLL_INTERVAL", &opts.PollInterval},
		{"XQ_TEST_CANCEL_POLL_INTERVAL", &opts.CancelPollInterval},
		{"XQ_TEST_RECHECK_INTERVAL", &opts.RecheckInterval},
		{"XQ_TEST_IDLE_TIMEOUT", &opts.IdleTimeout},
	} {
		value := os.Getenv(setting.env)
		if value == "" {
			continue
		}
		duration, err := time.ParseDuration(value)
		if err != nil || duration <= 0 {
			return fmt.Errorf("%s must be a positive Go duration, such as 100ms", setting.env)
		}
		*setting.dst = duration
	}
	return nil
}
