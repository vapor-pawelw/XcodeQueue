package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"xcodequeue/internal/classifier"
	"xcodequeue/internal/cli"
	"xcodequeue/internal/ports"
	"xcodequeue/internal/process"
	"xcodequeue/internal/repository"
	"xcodequeue/internal/runner"
	"xcodequeue/internal/store"
)

const workerCommand = "__worker"

func main() {
	ctx := context.Background()
	var stop context.CancelFunc
	// A full stdout pipe can block Write even after context cancellation.
	// Logs are read-only, so let SIGINT/SIGTERM stop that client directly.
	if len(os.Args) < 2 || os.Args[1] != "logs" {
		ctx, stop = signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	}
	code := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	if stop != nil {
		stop()
	}
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if code, handled := cli.WriteHelp(args, stdout, stderr); handled {
		return code
	}
	command, operands := args[0], args[1:]
	inheritWorkerLock := false
	fail := func(err error) int {
		fmt.Fprintf(stderr, "xq %s: %v\n", command, err)
		return 1
	}
	switch command {
	case "version", "--version":
		if len(operands) != 0 {
			fmt.Fprintln(stderr, "Usage: xq version | xq --version")
			return 2
		}
		if _, err := fmt.Fprintln(stdout, "xq", version()); err != nil {
			return fail(err)
		}
		return 0
	case "run":
		if os.Getenv(process.JobEnvVar) != "" {
			return fail(fmt.Errorf("already inside a queued job. Run the program directly from the queued wrapper"))
		}
	case "hook":
		if len(operands) != 1 || operands[0] != "classify" {
			fmt.Fprintln(stderr, "Usage: xq hook classify")
			return 2
		}
	case workerCommand:
		if len(operands) == 2 && operands[1] == runner.InheritWorkerLockFlag {
			inheritWorkerLock = true
			operands = operands[:1]
		}
		if len(operands) != 1 || !filepath.IsAbs(operands[0]) {
			fmt.Fprintln(stderr, "Usage: xq __worker ABSOLUTE_STATE_DIR")
			return 2
		}
	}

	repo, err := repository.New("", "")
	if err != nil {
		return fail(err)
	}
	if command == "hook" {
		if err := classifier.RunHook(ctx, stdin, stdout, classifier.RepositoryResolver(repo)); err != nil {
			return fail(err)
		}
		return 0
	}

	supervisor := process.New(process.Options{})
	opts := runner.Options{RequiredPaths: runner.StateRequiredPaths}
	var cwd string
	if command != workerCommand {
		cwd, err = os.Getwd()
		if err != nil {
			return fail(err)
		}
	}
	switch command {
	case "install":
		return runInstall(ctx, repo, cwd, operands, stdout, stderr)
	case workerCommand:
		if err := configureWorker(&opts); err != nil {
			return fail(err)
		}
	}

	queueRunner, err := newRunner(repo, supervisor, opts)
	if err != nil {
		return fail(err)
	}
	if command == "clean" {
		return runClean(ctx, repo, supervisor, queueRunner.VerifyPoolSlot, cwd, operands, stdout, stderr)
	}
	if command == workerCommand {
		serve := queueRunner.Serve
		if inheritWorkerLock {
			serve = queueRunner.ServeInherited
		}
		if err := serve(ctx, operands[0]); err != nil {
			return fail(err)
		}
		return 0
	}
	return cli.New(repo, openStore, queueRunner, supervisor).Run(ctx, cwd, args, stdout, stderr)
}

func openStore(dir string) (ports.Store, error) {
	return store.New(dir)
}
