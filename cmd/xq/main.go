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

const (
	workerCommand = "__worker"
	usage         = `Usage:
  xq init [--use-main-worktree | --builder-pool]
  xq run [--isolated] [--snapshot [--include PATH]...] [--request-id ID] [--wait-timeout DURATION] [--run-timeout DURATION] -- PROGRAM ARG...
  xq status [JOB] [--json]
  xq logs JOB [--tail N] [--follow | -f]
  xq wait JOB [--timeout DURATION]
  xq cancel JOB [--if-queued]
  xq pause [--abort [--if-active JOB]]
  xq resume
  xq doctor [--json]
  xq recover
  xq install <claude|codex|opencode|all>
  xq clean [--apply] [--json]
  xq version | xq --version

--builder-pool enables two dedicated builders. --isolated asserts that the
command avoids shared outputs, daemons, simulators and devices.
Use a job reference such as job-1. Wait defaults to five minutes.
Logs show the last 100 lines by default. --follow streams new output until
the job finishes. Ctrl-C stops the reader and leaves the job alone.`
)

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
	if len(args) == 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	if helpRequested(args) {
		return printHelp(stdout, stderr, usage)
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

func helpRequested(args []string) bool {
	return len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help")
}

func printHelp(stdout, stderr io.Writer, usage string) int {
	if _, err := fmt.Fprintln(stdout, usage); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}
