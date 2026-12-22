package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"xcodequeue/internal/model"
	"xcodequeue/internal/ports"
)

type command struct {
	name     string
	jobRef   string
	main     bool
	pool     bool
	poolIf   ports.PoolCondition
	json     bool
	abort    bool
	ifQueued bool
	ifActive string
	ifJob    string
	ifQueue  string
	ifBlock  string
	tail     int
	follow   bool
	timeout  time.Duration
	request  model.JobRequest
	capture  bool
	includes []string

	freshWorker   bool
	historyLimit  *int // nil includes all completed jobs.
	bazelLocation ports.BazelLocation
	probeIdle     bool
}

func parse(args []string) (command, error) {
	if len(args) == 0 {
		return command{}, errors.New(usageText())
	}
	cmd := command{name: args[0]}
	args = args[1:]
	flags := flag.NewFlagSet(cmd.name, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	if cmd.name == "pause" || cmd.name == "resume" {
		flags.Func("if-queue", "", func(token string) error {
			if token == "" || cmd.ifQueue != "" {
				return errors.New("expected one nonempty queue token")
			}
			cmd.ifQueue = token
			return nil
		})
	}
	if cmd.name == "cancel" || cmd.name == "pause" {
		flags.Func("if-job", "", func(token string) error {
			if token == "" || cmd.ifJob != "" {
				return errors.New("expected one nonempty job control token")
			}
			cmd.ifJob = token
			return nil
		})
	}
	if cmd.name == "doctor" || cmd.name == "recheck" {
		location := func(name string, target *string) {
			flags.Func(name, "", func(path string) error {
				if !filepath.IsAbs(path) || filepath.Clean(path) == "/" || cmd.bazelLocation.Provided() {
					return errors.New("expected one absolute Bazel output base or search root")
				}
				*target = path
				return nil
			})
		}
		location("bazel-output-base", &cmd.bazelLocation.OutputBase)
		location("bazel-search-root", &cmd.bazelLocation.SearchRoot)
	}
	switch cmd.name {
	case "init":
		flags.BoolVar(&cmd.main, "use-main-worktree", false, "")
		flags.BoolVar(&cmd.pool, "builder-pool", false, "")
		for _, condition := range []ports.PoolCondition{ports.PoolIfUnregistered, ports.PoolIfPausedSingle} {
			flags.BoolFunc(string(condition), "", func(value string) error {
				if value != "true" {
					return fmt.Errorf("use --%s without a value", condition)
				}
				if cmd.poolIf != "" && cmd.poolIf != condition {
					return errors.New("--if-unregistered and --if-paused-single are mutually exclusive")
				}
				cmd.poolIf = condition
				return nil
			})
		}
	case "run":
		end := slices.Index(args, "--")
		if end < 0 || end+1 == len(args) || args[end+1] == "" {
			return command{}, errors.New("usage: xq run [options] -- PROGRAM ARG...")
		}
		cmd.request.Argv = args[end+1:]
		args = args[:end]
		label := func(name string, dest *string) {
			flags.Func(name, "", func(value string) error {
				if *dest != "" || strings.TrimSpace(value) == "" {
					return errors.New("expected one nonempty value")
				}
				*dest = value
				if err := cmd.request.Labels.Validate(); err != nil {
					return err
				}
				*dest = strings.TrimSpace(value)
				return nil
			})
		}
		label("title", &cmd.request.Labels.Title)
		label("branch-label", &cmd.request.Labels.BranchLabel)
		label("description", &cmd.request.Labels.Description)
		flags.BoolVar(&cmd.request.Isolated, "isolated", false, "")
		flags.StringVar(&cmd.request.RequestID, "request-id", "", "")
		flags.DurationVar(&cmd.request.WaitTimeout, "wait-timeout", 0, "")
		flags.DurationVar(&cmd.request.RunTimeout, "run-timeout", 0, "")
		flags.BoolVar(&cmd.capture, "snapshot", false, "")
		flags.Func("include", "", func(path string) error {
			if path == "" {
				return errors.New("path is empty")
			}
			cmd.includes = append(cmd.includes, path)
			return nil
		})
	case "status":
		flags.BoolVar(&cmd.json, "json", false, "")
		flags.Func("history-limit", "", func(value string) error {
			limit, err := strconv.Atoi(value)
			if err != nil || limit < 0 {
				return errors.New("expected a non-negative integer")
			}
			cmd.historyLimit = &limit
			return nil
		})
	case "doctor":
		flags.BoolVar(&cmd.json, "json", false, "")
		flags.BoolFunc("probe-idle", "", func(value string) error {
			if value != "true" || cmd.probeIdle {
				return errors.New("use --probe-idle once without a value")
			}
			cmd.probeIdle = true
			return nil
		})
		flags.Func("bazel", "", func(ref string) error {
			if ref == "" || ref[0] == '-' || cmd.jobRef != "" {
				return errors.New("expected one job reference")
			}
			cmd.jobRef = ref
			return nil
		})
	case "logs":
		flags.IntVar(&cmd.tail, "tail", 100, "")
		flags.BoolVar(&cmd.follow, "follow", false, "")
		flags.BoolVar(&cmd.follow, "f", false, "")
	case "wait":
		flags.DurationVar(&cmd.timeout, "timeout", 5*time.Minute, "")
	case "pause":
		flags.BoolVar(&cmd.abort, "abort", false, "")
		flags.Func("if-active", "", func(ref string) error {
			if ref == "" {
				return errors.New("job reference is empty")
			}
			cmd.ifActive = ref
			return nil
		})
	case "cancel":
		flags.BoolVar(&cmd.ifQueued, "if-queued", false, "")
	case "recheck":
		flags.Func("if-block", "", func(token string) error {
			if token == "" || cmd.ifBlock != "" {
				return errors.New("expected one nonempty recheck token")
			}
			cmd.ifBlock = token
			return nil
		})
	case "resume":
		flags.BoolFunc("fresh-worker", "", func(value string) error {
			if value != "true" || cmd.freshWorker {
				return errors.New("use --fresh-worker once without a value")
			}
			cmd.freshWorker = true
			return nil
		})
	case "recover":
	default:
		return command{}, fmt.Errorf("unknown command %q. Run xq --help", cmd.name)
	}

	if err := flags.Parse(args); err != nil {
		return command{}, fmt.Errorf("xq %s: %w", cmd.name, err)
	}
	rest := flags.Args()
	switch cmd.name {
	case "status", "logs", "wait", "cancel", "recheck":
		// Accept options before or after the single job reference.
		if len(rest) > 0 {
			cmd.jobRef = rest[0]
			if err := flags.Parse(rest[1:]); err != nil {
				return command{}, fmt.Errorf("xq %s: %w", cmd.name, err)
			}
			rest = flags.Args()
			if cmd.jobRef == "" {
				return command{}, fmt.Errorf("xq %s: job reference is empty", cmd.name)
			}
		}
		if cmd.name != "status" && cmd.jobRef == "" {
			return command{}, fmt.Errorf("xq %s requires a job reference", cmd.name)
		}
	}
	if len(rest) > 0 {
		return command{}, fmt.Errorf("xq %s: unexpected argument %q", cmd.name, rest[0])
	}
	switch {
	case cmd.main && cmd.pool:
		return command{}, errors.New("xq init: --builder-pool requires dedicated worktrees")
	case cmd.poolIf != "" && !cmd.pool:
		return command{}, fmt.Errorf("xq init: --%s requires --builder-pool", cmd.poolIf)
	case len(cmd.includes) != 0 && !cmd.capture:
		return command{}, errors.New("xq run: --include requires --snapshot")
	case cmd.historyLimit != nil && cmd.jobRef != "":
		return command{}, errors.New("xq status: --history-limit cannot be used with a job reference")
	case cmd.name == "doctor" && cmd.bazelLocation.Provided() && cmd.jobRef == "":
		return command{}, errors.New("xq doctor: --bazel-output-base and --bazel-search-root require --bazel JOB")
	case cmd.probeIdle && (cmd.jobRef == "" || cmd.bazelLocation.Provided()):
		return command{}, errors.New("xq doctor: --probe-idle requires --bazel JOB and does not accept output base options")
	case cmd.name == "recheck" && cmd.ifBlock == "":
		return command{}, errors.New("xq recheck requires --if-block TOKEN from xq status JOB --json")
	case cmd.ifQueue != "" && cmd.abort:
		return command{}, errors.New("xq pause: use --if-active JOB and --if-job TOKEN to guard an abort")
	case cmd.ifActive != "" && !cmd.abort:
		return command{}, errors.New("xq pause: --if-active requires --abort")
	case cmd.name == "pause" && cmd.ifJob != "" && cmd.ifActive == "":
		return command{}, errors.New("xq pause: --if-job requires --abort --if-active JOB")
	case cmd.request.WaitTimeout < 0 || cmd.request.RunTimeout < 0:
		return command{}, errors.New("xq run: timeouts must be non-negative")
	case cmd.name == "wait" && cmd.timeout <= 0:
		return command{}, errors.New("xq wait: --timeout must be positive")
	case cmd.name == "logs" && cmd.tail <= 0:
		return command{}, errors.New("xq logs: --tail must be positive")
	}
	return cmd, nil
}
