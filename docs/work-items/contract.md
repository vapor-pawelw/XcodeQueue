# Shared implementation contract

Planning decisions for this batch are Go for the local `xq` binary, macOS as the
first supported platform, and a small native macOS GUI. Use a single local runner
per repository and file-based state. Keep packages independently testable and
compose them at the CLI entry point. The numbered work items refine
[architecture.md](../architecture.md) where it still offers alternative designs.

## Repository and builder

- One queue per canonical Git common directory. A task worktree supplies its
  branch and working directory at submission. By default the CLI selects local
  `HEAD` and reports excluded edits. With `--snapshot` it selects a synthetic
  child of `HEAD` built from the current worktree bytes of indexed paths and
  exact nonignored untracked files named by `--include`. The real index remains
  untouched. A snapshot must come from outside the registered builder worktrees.
  The worker disables checkout filters for snapshots and verifies the staged
  input and selected payloads after LFS materialization. Local commits need no
  push. Protect the selected SHA with a queue-owned local ref until the job is
  finalized.
- `xq init` creates a dedicated linked worktree at
  `~/.local/share/xcodequeue/builders/<repo-id>`. `xq init --use-main-worktree`
  explicitly registers the repository's main worktree. `xq init --builder-pool`
  enables two persistent dedicated slots and preserves existing queue history.
  An ordinary job requires exclusive dispatch. A caller can use `--isolated`
  for work with separate outputs and no shared mutable resources.
- A job checks out its pinned commit detached in the selected registered builder. Before
  switching, record the original branch or detached SHA. The full lease covers
  preparation, execution and safe restoration. Preserve user changes and block future
  jobs if restoration is uncertain. Only a registered builder can be switched.
- Keep state and logs under `~/.local/state/xcodequeue/<repo-id>`, independently of
  the builder. Temporary fixtures use separate state roots. Never use a Git checkout
  as the queue state store.

## CLI and state

Use `xq -C DIR COMMAND …` to select a source working directory explicitly for
repository commands. The prefix applies to `xq` only. Arguments after the
submission separator belong to the requested program. Hooks obtain the actual
working directory from the client event.

| Command | Contract |
| --- | --- |
| `xq help [COMMAND]` / `xq version` | Read command usage, examples or the installed version, including outside a worktree. |
| `xq init [--use-main-worktree \| --builder-pool]` | Register a builder or a pool of dedicated builders for the current repository. |
| `xq init --builder-pool [--if-unregistered \| --if-paused-single]` | Guard pool setup against a competing registration or resume. A conditional refusal requires a fresh review. |
| `xq run [--title TEXT] [--branch-label TEXT] [--description TEXT] [--isolated] [--snapshot [--include PATH]...] [--request-id ID] [--wait-timeout DURATION] [--run-timeout DURATION] -- PROGRAM ARG...` | Save an argv array and pinned commit, return a numbered job reference after admission. The worker runs it from the equivalent directory within the selected builder. |
| `xq status [JOB \| --history-limit N] [--json]` | Return the queue or one job. A limit keeps every queued and active job and the N most recently admitted completed jobs. |
| `xq logs JOB [--tail N] [--follow \| -f]` | Read a bounded tail, optionally streaming subsequent output through completion. Interrupting the reader leaves the job alone. A possible rotation gap produces a warning and exit 1. |
| `xq wait JOB [--timeout DURATION]` | Return the terminal outcome. A client timeout exits 124 and leaves the job queued or running. |
| `xq cancel JOB [--if-queued] [--if-job TOKEN]` | Cancel a queued job or request cancellation of an active job. The guards require a still-queued job and a matching admission respectively. |
| `xq pause [--if-queue TOKEN]` / `xq resume [--if-queue TOKEN]` | Pause or resume dispatch. The optional guard requires the registration from the displayed queue. |
| `xq resume --fresh-worker [--if-queue TOKEN]` | Require paused, verified idle builders. Hand waiting work to the invoking executable after its worker acknowledges startup. Existing wait deadlines continue to apply. |
| `xq pause --abort` | Pause and request cancellation of the only active job. Multiple active jobs require a target. |
| `xq pause --abort --if-active JOB [--if-job TOKEN]` | Atomically pause and request cancellation of a matching active job. A refusal leaves pause and the jobs unchanged. |
| `xq recheck JOB --if-block TOKEN [--bazel-output-base PATH \| --bazel-search-root DIR]` | Revalidate a completed job's process block and restore the corresponding checkout if verified. Preserve the job result, pause and all other blocks. |
| `xq doctor --bazel JOB [--bazel-output-base PATH \| --bazel-search-root DIR] [--json]` | Observe a completed job's eligible process block on macOS, including wrapper failures. Report fixed diagnostic categories without contacting the server or changing the queue. Exit 0 confirms report collection only. |
| `xq doctor --bazel JOB --probe-idle [--json]` | Optionally contact the same live server set using the nonblocking command check. May update Bazel's own log. Reports `idle_probe` without restoring files or changing the queue. Exit 0 confirms report collection only. |
| `xq doctor [--json]` / `xq recover` | Inspect diagnostics or explicitly recover interrupted work. Recovery preserves pause, rechecks pending deadlines and can dispatch work if unpaused. |
| `xq route [--json]` | Read-only check of the actual build directory. Return `queue` for registered Git repositories or `direct` for unrelated folders. An unresolved registration is an error. |
| `xq agents [--json]` | Compare account integration files with this binary. Client-side trust is separate. |
| `xq install [--global] <claude\|codex\|opencode\|all>` | Install the worktree-local integration by default or use `--global` once per account. |
| `xq clean [--apply [--if-preview TOKEN]] [--json]` | Preview dedicated builder cleanup by default. Guarded apply checks the inventory and physical checkout under maintenance before removing outputs. |

- Admit in durable FIFO order. `--request-id` retries return the same reference for
  the same request and reject reuse with different input. Snapshot source identity
  is deterministic for the same parent and captured tree. Queue timeout starts at
  admission and expires only a waiting job. The worker publishes the timeout on
  its next poll, including while paused, blocked or provisioning a pool.
  A stopped worker needs activation or recovery to enforce outstanding
  deadlines. Run timeout starts at child launch.
- A public job reference has the form `job-N`, where `N` is the durable
  admission sequence in decimal. Linked worktrees share the repository's
  counter. `status`, `logs`, `wait`, `cancel` and `recheck` accept both the numbered
  reference and an exact match for a previously printed opaque ID. CLI job
  IDs, including `id` and `active_job_id` in JSON, use the public reference.
- Phases are `queued`, `staging`, `checking_assets`, `running`, `stopping` and
  `restoring`. Terminal job outcomes are `succeeded`, `failed`, `cancelled` and
  `timed_out`. Builder health is a separate field. A job can be cancelled and its
  builder can still be blocked.
- Queue status exposes `schema_version`, `paused`, builder mode, path, health,
  block reason, `ready_to_edit`, active job ID and jobs in stable order. Pool
  status uses schema v2 with `builders` and `active_job_ids`. Job status
  exposes ID, sequence, phase or outcome, commit, branch, source path, argv,
  timestamps, queue duration, run duration, last captured output time, exit code
  and diagnostic when available. Timestamps are UTC. Durations in JSON are seconds.
  Last output is optional until the first bytes arrive and is never a cancellation
  trigger. See the [optional job context](45-job-context.md) for
  `source_mode`, `working_dir` and `isolated`. Limited responses report
  `omitted_history` when they exclude completed jobs. The durable history
  stays intact. [Large asset reports](32-large-diagnostics.md) include a
  sample, a count and the local path to the complete report.
- Queue status and ordinary doctor JSON include `dispatch_state` when a
  snapshot is available. In priority order, `maintenance` covers an active
  maintenance lease, `blocked` covers a shared hold or no usable slots,
  `paused` covers a manual pause, and `enabled` permits normal dispatch.
  The independent `paused` flag remains set during a block or maintenance
  if the operator paused the queue. An active lease counts as busy,
  so even a fully occupied queue can be enabled. A degraded pool can
  dispatch on its healthy slot. The field describes queue policy at read
  time. Job admission, worker liveness, a free slot and manual checkout
  access are separate concerns. Older binaries omit the field.
- Optional `title`, `branch_label` and `description` strings describe an
  admission for display. They are single-line UTF-8 with limits of 120,
  80 and 320 Unicode code points respectively. They do not change the
  branch, command, control identity or request-ID comparison. Replaying a
  submission preserves the original metadata. Each private
  `job-labels-N.json` covers 256 sequence numbers beside `state.json`.
  The state lock serializes publication. Readers match the sequence, ID and
  admission time and ignore missing or unreadable labels. An older worker
  can continue using its existing state format.
- Only `status JOB --json` can include `job.recheck_token`. This optional
  stale-action guard identifies the queue, admission, slot and exact block.
  XQ requires a recorded normal exit, no cancellation and complete launch
  and checkout evidence. Failed jobs with exit codes 1–255 qualify for
  `escaped_processes`. A helper-only recheck also requires a matching launch
  record, no daemon tool evidence and no remaining activity. Failed jobs
  with `server_activity_unverified` or `tool_activity_unverified` may
  request verification regardless of the outer command. The daemon check
  excludes Bazel's interrupt status (8) and possible shell signal statuses
  (128–255). It requires a matching launch, a recorded Bazel or Bazelisk
  client and proof of an idle or retired server. The job remains failed.
  A location hint cannot select helper-only recovery.
  For successful jobs the eligible diagnostics are `escaped_processes`,
  `server_activity_unverified` and `tool_activity_unverified`. For the last
  case the built-in check requires an idle Bazel server that existed at
  client exit or, only on a targeted recheck, matching [records of a
  retired server](../validation/target-mac.md#checking-a-previously-blocked-checkout).
  An empty scan or a caller-supplied path alone cannot clear it.
  Active leases or maintenance preclude a recheck. Under exclusive ownership
  the worker verifies the target again and repeats the normal process and
  checkout checks. An unpaused queue can dispatch pending jobs after the
  block clears.
- After a refused Bazel completion check, `recheck` keeps exit status 1
  and empty stdout. The last line of stderr can contain the redacted
  `doctor --bazel` JSON with an extra `at_recheck` category. The CLI
  takes one passive observation after releasing worker ownership. It
  omits the report if the requested block changes or the read fails.
  The report is informational and never triggers another recovery attempt.
- Use a short OS-locked transaction for state mutations and atomic replacement for
  durable state. The same mutation that claims a job checks pause and builder health.
  Abort-and-pause sets pause and records cancellation for the requested active job
  atomically. Multiple active jobs require `--if-active JOB`. Later jobs remain
  queued. `ready_to_edit` requires a paused queue with every builder idle and
  verified and with no maintenance lease. Queue status advertises
  support for `--if-active` with `guarded_abort` and for `--if-queued` with
  `guarded_cancel`. The [queue token](52-dispatch-controls.md) in `queue_token`
  guards plain pause and resume. A live job can carry a `control_token` for `--if-job`.
  [These guards](42-queued-cancellation.md) are checked in the same store
  transaction as the action. Older clients may omit the optional fields.
- The worker survives submitter exit. A wedged or crashed worker with unverified child
  activity or checkout blocks dispatch. Clearing a stale PID alone cannot release a
  lease. Cancellation and timeout keep the job and its logs in history.
- Run argv directly without a shell. The CLI is for trusted local callers. The GUI
  exposes status and specific controls. Capture logs in private bounded files, avoid
  recording credentials or the environment in state, and document that child output
  can itself contain sensitive data. Preserve existing Bazel settings.
  The worker supplies `XQ_BAZEL_OUTPUT_BASE` as an optional stable path
  for wrappers. A single builder and the first pool slot share this path.
  The [completed-client check](../validation/target-mac.md#what-xq-can-verify)
  uses the existing local server and never launches a replacement.
- The CLI selects the repository from its current working directory. `xq logs`
  writes its initial bounded tail and any subsequent live output to stdout. Command refusals exit nonzero
  with an actionable diagnostic on stderr. GUI controls use the exit status to
  determine whether the CLI accepted the request.
- `xq clean --json` provides a `preview_token` for `--apply --if-preview`.
  Both preview and apply report `schema_version` (currently `1`),
  `applied` (whether cleanup ran), `estimated_bytes`, `entries` (an array with
  `path`, `bytes` and `kind`) and `failures` (an array with `path` and `message`).
  Estimates count bytes before deletion. Emit both arrays even when empty. A
  refusal before cleanup exits nonzero with a diagnostic. When apply returns a
  report with per-path failures, emit the JSON report and describe the failures
  on stderr with a nonzero exit status.

## Agent boundary

The [account skill](../../integrations/shared/account-SKILL.md) checks the source
directory before a build. The worktree skill retains its project-specific
instructions. All three clients use one classifier and the same registration
lookup as `route`. Known build/test/generate/project launch commands in a
registered repository are blocked with a [hint about current edits and HEAD](51-agent-guidance.md). Routine read-only commands,
already queued commands, and unrelated repos pass. The hook acts before execution and
does not silently rewrite compound shell expressions. Document coverage by client
and version. Installation does not grant tool permissions. The client chooses
whether to load and trust its hooks.

The [skill conflict convention](../../README.md#use-your-own-project-skills)
is guidance for the agent. Hooks do not read external skills or use their
markers to change routing.
