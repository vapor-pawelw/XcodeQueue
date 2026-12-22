package cli

import (
	"fmt"
	"io"
	"strings"
)

// Public commands live in one index even when the executable supplies the
// handler (install, clean, version). Keep the internal worker out of help.
type helpTopic struct {
	name    string
	syntax  string
	summary string
	details string
}

var topics = []helpTopic{
	{"init", "[--use-main-worktree | --builder-pool]", "Set up a build queue for this Git repository.",
		`The default is a dedicated linked worktree. --use-main-worktree lets the
worker change the main checkout during builds. Pause and check ready_to_edit
before editing that checkout.

--builder-pool uses two dedicated worktrees. Only isolated jobs can overlap.
For a guarded setup, add --if-unregistered to create a new pool or
--if-paused-single to expand a paused single dedicated queue.`},
	{"route", "[--json]", "Check whether a build directory uses XcodeQueue.",
		`Run xq -C DIR route to check the actual build directory without changing it.
queue means submit through xq from that directory, even when paused.
direct means run the original command normally with the usual permissions.
On an error, inspect the problem instead of bypassing a possible queue.
Linked worktrees share a queue. Independent clones have separate registrations.

  xq -C ./App route --json`},
	{"run", "[OPTIONS] -- PROGRAM [ARG...]", "Queue a build or test and print its job reference.",
		`The default input is the local HEAD. Arguments after -- go to the program
directly. The command runs in the corresponding builder subdirectory.

  --title TEXT              Name this job (up to 120 characters).
                            The app displays up to four words.
  --branch-label TEXT       Legacy branch metadata (up to 80 characters).
                            The app displays the Git branch name.
  --description TEXT        Why this job is running (up to 320 characters).
  --snapshot                Capture working bytes of indexed files.
  --include PATH            With --snapshot, add a nonignored untracked file.
                            Use literal paths relative to the worktree root. Repeat as needed.
  --isolated                Allow overlap in a pool only when the command
                            avoids shared outputs and daemons, and uses
                            no simulators or devices.
  --request-id ID           Retry an identical submission with the same ID.
  --wait-timeout DURATION   Limit time in the queue, for example 10m.
  --run-timeout DURATION    Limit execution time, for example 30m.

Labels are optional, single-line and saved in local history. A request-ID
retry keeps the original labels. Do not put secrets in them.

  xq run --title "Verify cart totals" -- swift test
  xq run --snapshot -- xcodebuild -scheme App build`},
	{"status", "[JOB | --history-limit N] [--json]", "Inspect all jobs or one job.",
		`Use a job reference such as job-12. --history-limit N keeps every active
and queued job plus the N most recently admitted completed jobs. Use zero
for just the pending and active jobs. Stored history is preserved.
Queue dispatch_state is enabled, paused, blocked or maintenance. An
enabled queue can be busy. ready_to_edit controls manual builder edits
and is always false while unpaused. Never wait for it to submit a job.
Completed jobs keep their outcome and diagnostic after restoration.
An eligible completed job exposes job.recheck_token in status JOB --json.

  xq status --history-limit 20 --json`},
	{"logs", "JOB [--tail N] [--follow | -f]", "Read output or follow it live.",
		`Start with the last 100 lines by default. --follow continues until the job
finishes. Ctrl-C stops the reader and leaves the job running. Use xq wait
for the job result. A gap in rotated logs produces a warning and exit 1.

  xq logs job-12 -f`},
	{"wait", "JOB [--timeout DURATION]", "Wait for a job result.",
		`The default timeout is five minutes. Exit 0 means the job succeeded.
Exit 1 indicates an unsuccessful job or a command error. A client timeout
exits 124 and leaves the job in the queue.

  xq wait job-12 --timeout 20m`},
	{"cancel", "JOB [--if-queued] [--if-job TOKEN]", "Cancel a waiting job or request an active job to stop.",
		`Use --if-queued to avoid interrupting a build that has already started.
To require the same queue and admission, pass --if-job TOKEN with the
control_token shown by xq status JOB --json while the job is pending.
Check xq status JOB for the final outcome and restoration progress.`},
	{"pause", "[--if-queue TOKEN | --abort [--if-active JOB [--if-job TOKEN]]]", "Stop dispatching new work.",
		`For a simple pause, use --if-queue TOKEN with queue_token from xq status --json
to verify the selected queue before changing it.
Active jobs finish normally unless you pass --abort. To cancel a particular
active job and pause in one step, use --abort --if-active JOB. You can also
pass --if-job TOKEN with that job's control_token from xq status JOB --json.
A changed target leaves dispatch untouched. Check ready_to_edit in
xq status --json before editing a builder.`},
	{"resume", "[--fresh-worker] [--if-queue TOKEN]", "Allow the worker to dispatch queued jobs.",
		`Pass --if-queue TOKEN with queue_token from xq status --json to resume only
the displayed queue. A mismatch leaves dispatch untouched.
After updating xq, pause and wait for Ready to edit. Use --fresh-worker
to hand queued work to this binary without cancelling or resubmitting it.
The queue must be paused, idle and healthy. Wait deadlines still apply.
The next submission to an empty, healthy queue starts its own worker.
Use xq doctor to inspect a builder that remains blocked.`},
	{"doctor", "[--bazel JOB [--bazel-output-base PATH | --bazel-search-root DIR | --probe-idle]] [--json]", "Inspect builder health and recovery diagnostics.",
		`Run this in a worktree of the affected repository. Check dispatch_state
for job dispatch and ready_to_edit only for manual builder edits.
The command can print a report and return a nonzero exit code when it
detects a problem.

Use --bazel JOB for a redacted report on a completed job's current process
block, including wrapper failures. The default report never contacts
Bazel. After shutdown, XQ looks for the job's original records in the
saved output base and standard Bazel caches, including rules_xcodeproj.
For a custom cache, pass --bazel-search-root DIR to search up to five
levels below it, or --bazel-output-base PATH for the exact base.
Use absolute paths. Each option limits the search to that location.

With --probe-idle, XQ can ask each matching live server for its PID using
the nonblocking command lock. This can update Bazel's own command log.
Neither mode clears the block, restores files or starts a worker.
Exit 0 means the report was collected, even if a probe failed or was skipped.
Only the --bazel report omits local paths, command arguments and tokens.`},
	{"recheck", "JOB --if-block TOKEN [--bazel-output-base PATH | --bazel-search-root DIR]", "Verify a completed job's processes and restore its checkout.",
		`Use job.recheck_token from xq status JOB --json for that exact admission.
Eligible jobs include commands that exited normally with unverified
processes. Failed jobs need a matching launch and all extra helpers must
have exited. XQ checks the recorded Bazel client and its original server
independently of the outer command, including an Xcode exit 65 through a
wrapper. The build stays failed. Cancellation and timeouts are ineligible.
The worker repeats its safety checks before restoring the checkout. It
never stops a process or changes pause state. Other queued jobs can start
if dispatch is already enabled. A refusal does not clear a block.
Check xq status --history-limit 0 --json for current dispatch. If the
block is already gone, stop rechecking. The job result stays in history.
After a Bazel refusal, share only the last JSON line of stderr if present.
It includes at_recheck and a passive observation of the same block.
If missing and the same block remains, use xq doctor --bazel JOB --json
without repeating recheck.
After a tool_activity_unverified block or a failed command with
recorded Bazel activity, XQ can check the original server's retirement.
If the client file changed after exit, this requires an independent record
from the original worker. A cache path cannot replace that record.
Run doctor --bazel JOB first. For retired_records_match, review the same
job and token. Repeat any --bazel-output-base PATH or --bazel-search-root
DIR option from the report. Do not start Bazel to find a path. XQ repeats
verification and refuses retirement while a server is live.`},
	{"recover", "", "Recheck the queue and safely restore interrupted work.",
		`Run xq doctor first. Resolve the reported issue and preserve any worktree
edits before retrying. Pending jobs can resume if the queue is unpaused.`},
	{"agents", "[--worktree] [--json]", "Check the account and optionally this worktree without installing anything.",
		`Reports installed, missing, update, conflict or unavailable for each client.
Installed means the files match this xq. Review hook trust in the client.
Use --worktree to preview moving existing project integrations to your
account. Review the files and use the per-client preview_token with install.
Use xq -C DIR route to check whether a project uses the queue.`},
	{"install", "[--global] <claude|codex|opencode|all>", "Install agent skills and hooks for your account or this worktree.",
		`Use --global once per account to cover every linked worktree, including
future ones. Hooks request queueing only for repositories set up with xq.
The account helper works independently of the Terminal command.

To migrate one client, review xq agents --worktree and run
  xq install --global CLIENT --migrate-worktree TOKEN
This backs up the approved files, verifies the account installation and
removes only the reviewed XcodeQueue files and hooks in this worktree.

Without --global, files go in the current Git worktree. Avoid enabling
both scopes for the same client. Review the printed trust instructions.

  xq install --global codex`},
	{"clean", "[--apply [--if-preview TOKEN]] [--json]", "Preview or remove registered builder outputs.",
		`Pause and wait for an idle, verified dedicated builder. Review xq clean
--json, then pass its preview_token to --apply --if-preview TOKEN. A changed
plan requires a fresh preview. An unguarded --apply uses the latest plan.`},
	{"version", "", "Show the xq build version (also xq --version).", ""},
}

func (t helpTopic) invocation() string {
	return strings.TrimSpace("xq " + t.name + " " + t.syntax)
}

func usageText() string {
	var b strings.Builder
	b.WriteString("Usage: xq [-C DIR] COMMAND [OPTIONS]\n\n  -C DIR      Use this directory as the source for repository commands.\n\n")
	for _, t := range topics {
		fmt.Fprintf(&b, "  %-12s%s\n", "xq "+t.name, t.summary)
	}
	b.WriteString(`
  xq run --snapshot -- xcodebuild -scheme App build
  xq logs job-1 --follow
  xq status --history-limit 20
  xq cancel job-2 --if-queued

Use xq help COMMAND for options and examples.`)
	return b.String()
}

// WriteHelp handles public help requests before working-directory lookup,
// repository discovery, nested submission checks or worker initialization.
// Matching exact argument forms keeps program options after -- opaque.
func WriteHelp(args []string, out, errOut io.Writer) (int, bool) {
	flag := func(s string) bool { return s == "--help" || s == "-h" }
	var name string
	switch {
	case len(args) == 0:
		fmt.Fprintln(errOut, usageText())
		return 2, true
	case len(args) == 1 && (args[0] == "help" || flag(args[0])):
		return writeHelpText(out, errOut, usageText()), true
	case len(args) == 2 && args[0] == "help":
		name = args[1]
	case len(args) == 2 && (flag(args[1]) || args[1] == "help" && (args[0] == "clean" || args[0] == "install")):
		name = args[0]
	default:
		return 0, false
	}
	for _, t := range topics {
		if t.name == name {
			text := "Usage: " + t.invocation() + "\n\n" + t.summary
			if t.details != "" {
				text += "\n\n" + t.details
			}
			return writeHelpText(out, errOut, text), true
		}
	}
	fmt.Fprintf(errOut, "Unknown help topic %q. Run xq --help.\n", name)
	return 2, true
}

func writeHelpText(out, errOut io.Writer, text string) int {
	if _, err := fmt.Fprintln(out, text); err != nil {
		fmt.Fprintln(errOut, err)
		return 1
	}
	return 0
}
