# XQ-01 contracts

The module path is `xcodequeue`. Build with Go 1.26 or later. The foundation
uses the standard library and was tested with Go 1.26.4 on Darwin arm64.

## Package ownership

| Package or path | Work item | Responsibility |
| --- | --- | --- |
| `internal/model`, `internal/ports`, `testdata/contracts` | XQ-01 | Shared data, interface signatures and JSON examples |
| `internal/repository` | XQ-02 | Canonical Git identity, builder registration and job refs |
| `internal/store` | XQ-03 | Repository-scoped durable state, locks and atomic transitions |
| `internal/process` | XQ-04 | Child lifecycle, activity verification and bounded logs |
| `internal/checkout` | XQ-05 | Preflight, detached staging and safe restoration |
| `internal/assets` | XQ-06 | Local LFS inspection and materialization |
| `internal/classifier` | XQ-07 | Command classification |
| `integrations/shared` | XQ-08 | Canonical skill and instruction template |
| `internal/runner` | XQ-09 | Worker activation, lease lifecycle and recovery |
| `internal/cli` | XQ-10 | CLI handling and stable status projection |
| `internal/install` | XQ-11 | Owned asset and config installation |
| `integrations/{claude,codex,opencode}` | XQ-12–14 | Agent adapters and per-client manifests |
| `internal/cleanup` | XQ-15 | Cleanup preview and maintenance apply |
| `gui` | XQ-16 | Native client using the CLI |
| `cmd/xq`, `integrations/embed.go` | XQ-17 | Composition and embedded assets |
| `tests/e2e`, `docs/validation/target-mac.md` | XQ-18–19 | Integration and target Mac verification |

## Calling the Go ports

The method comments in [ports](../../internal/ports/) define the input, result
and error for each seam. Callers use `errors.Is` for the named errors. Other
errors carry operation context. XQ-17 injects the implementations into the CLI
and runner. No OS, Git or state-file implementation lives in the foundation.

- **Register and admit.** Resolve the caller location and source, then pin with
  a fresh, globally unique candidate job ID before the state transaction.
  Enqueue compares the command, selected source and both timeouts on a request
  ID replay. Source dirtiness is submission feedback outside the request.
  Unpin a candidate ref on replay or known rejection only when the caller can
  verify the candidate does not name an admitted job. A collision or an
  uncertain state write requires preserving the pin until reconciled.
  A terminal job's pin can be released with its expected commit. Keep a pin
  while blocked recovery still needs the staged commit. The repo setup and
  state initialization steps can each be retried after interruption.
- **Claim and restore.** State operations use a per-attempt lease token so an
  update from a previous claim cannot mutate a reclaimed job. A claim expires
  elapsed waiting deadlines even while paused or blocked. Return a temporarily
  busy main-worktree job to its original FIFO position only if staging was
  never attempted. The durable journal records the original checkout and
  intent before Stage, then launch intent before Start. Clear launch intent
  only when identity is durable or no build activity has been verified.
  Treat confirmed process quiescence and checkout restoration as separate
  evidence. Recovery uses the same checkout and process ports, including after
  a partial stage. If either is inconclusive, retain the block.
- **Supervise and recover.** The process handle owns the run deadline from
  child launch. It signals the start of stopping, then reports its result.
  The runner polls persisted cancellation and requests a stop through the
  handle. Do not treat the absence of a PID or output as proof of quiescence.
  A stopped result confirms both process-group and relevant tool activity
  have ceased. An inconclusive interrupted launch can be blocked even when
  no child identity was persisted.

## CLI status JSON, version 1

Use the five queue examples for `xq status --json` and
[job.json](job.json) for `xq status JOB --json`. Queue status always emits
`jobs` as an array, ordered by ascending admission sequence. An idle queue
omits `active_job_id`. The job `id` and queue `active_job_id` use `job-N`,
where `N` is the job's `sequence` in decimal. Health is `blocked` only with
a block reason. `dispatch_state` describes current job dispatch. It is
`enabled` for both idle and busy queues, `paused` on a manual pause,
`blocked` if no slot can dispatch, and `maintenance` during maintenance.
Blocked or maintenance states take precedence over a pause. Older clients
can omit the field.
`ready_to_edit` is true exactly when the queue is paused, has neither an
active nor maintenance lease, and has a healthy, verified checkout.
Queued jobs can remain in a paused, ready-to-edit queue. This flag applies
only to manual builder edits. It is always false when dispatch is enabled.

A job emits either `phase` while nonterminal or `outcome` after completion.
`source_path` is the absolute source worktree root. Detached submissions emit
an empty `branch`. Preserve the argument array, including embedded spaces.
The CLI formats timestamps as RFC 3339 UTC. Omit optional values until known,
including `last_output_at` until the first bytes arrive and `exit_code` when
there is no recorded exit code. Exit code zero is present when observed.

Queue seconds run from admission to claim, or to the current or terminal
time for an unclaimed job. A requeued attempt clears its claim time.
Run seconds are omitted before launch and otherwise run from child start
to exit or the current time. Restoration time is outside the run duration.
Durations may be fractional. These examples describe the CLI wire format.
XQ-03 owns independent versioning for the on-disk state.

## Installer asset manifest, version 1

[install-manifest.json](install-manifest.json) illustrates the format.
Each manifest targets one client. `all` is a CLI selector for the three
manifests. Copy the shared bytes from `integrations/shared/SKILL.md` to
`skill_destination`. File sources address the embedded assets and
`destination`, `skill_destination` and config `path` are repository-relative.
Use clean slash-separated paths and check resolved destinations stay under the
repository root, including paths that traverse symlinks. Identical destinations
can be shared when their content and executable modes agree.

The installer owns structured editing for each declared config format. `key`
is an array of object keys, so a key containing a dot remains literal. For
`set`, create a missing key and leave a structurally equal existing value
alone. A different existing value is a conflict. For `append`, create a
missing array or add one item to the existing array. An item structurally equal
to `value` is already installed. An optional nonempty `match` path selects a
stable identity inside an entry, and the same identity with different content
is a conflict. At array levels the match path uses zero-based decimal indices.
The path must exist in the manifest value. Entries missing that identity path
are unrelated. Existing container type mismatches are conflicts. Preserve the
original file on conflicts or parse errors, and preserve unrelated config.
Report `trust_step` when supplied. Each client adapter owns verification of
its actual paths, event shape and trust steps.
