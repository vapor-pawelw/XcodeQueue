package main

import (
	"context"
	"encoding/json"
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
	_, args, _ := splitDirectory(os.Args[1:])
	if len(args) == 0 || args[0] != "logs" {
		ctx, stop = signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	}
	code := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	if stop != nil {
		stop()
	}
	os.Exit(code)
}

// Only consume the prefix. In particular -C in program argv belongs to
// the submitted tool, and the worker must keep its own current directory.
func splitDirectory(args []string) (string, []string, bool) {
	if len(args) == 0 || args[0] != "-C" {
		return "", args, true
	}
	if len(args) < 3 || args[1] == "" || args[2] == "-C" || args[2] == workerCommand || args[2] == "hook" {
		return "", nil, false
	}
	return args[1], args[2:], true
}

func commandDirectory(dir string) (string, error) {
	if dir == "" {
		return os.Getwd()
	}
	// Follow links before normalizing "..", including for relative paths.
	if !filepath.IsAbs(dir) {
		base, err := os.Getwd()
		if err != nil {
			return "", err
		}
		dir = base + string(filepath.Separator) + dir
	}
	path, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%q is not a directory", dir)
	}
	return path, nil
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	dir, args, valid := splitDirectory(args)
	if !valid {
		fmt.Fprintln(stderr, "Usage: xq [-C DIR] COMMAND [OPTIONS]")
		return 2
	}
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
		if len(operands) != 1 || (operands[0] != "classify" && operands[0] != "pre-tool-use") {
			fmt.Fprintln(stderr, "Usage: xq hook classify | pre-tool-use")
			return 2
		}
	case "agents":
		return runAgents(ctx, dir, operands, stdout, stderr)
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
		handle := classifier.RunHook
		if operands[0] == "pre-tool-use" {
			handle = classifier.RunPreToolUse
		}
		if err := handle(ctx, stdin, stdout, classifier.RepositoryResolver(repo)); err != nil {
			return fail(err)
		}
		return 0
	}

	supervisor := process.New(process.Options{})
	opts := runner.Options{RequiredPaths: runner.StateRequiredPaths}
	var cwd string
	if command != workerCommand {
		cwd, err = commandDirectory(dir)
		if err != nil {
			return fail(err)
		}
	}
	switch command {
	case "route":
		if len(operands) > 1 || (len(operands) == 1 && operands[0] != "--json") {
			fmt.Fprintln(stderr, "Usage: xq [-C DIR] route [--json]")
			return 2
		}
		route, err := classifier.ResolveRoute(ctx, repo, cwd)
		if err != nil {
			return fail(err)
		}
		if len(operands) == 1 {
			err = json.NewEncoder(stdout).Encode(route)
		} else {
			_, err = fmt.Fprintln(stdout, route.Decision)
		}
		if err != nil {
			return fail(err)
		}
		return 0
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
