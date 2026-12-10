# XQ-03 · Durable state and transitions

**Input** · [Foundation](01-foundation.md).
**Handoff** · [Runner](09-runner.md), [CLI](10-cli.md), [cleanup](15-cleanup.md).

**Own** · `internal/store/` and its fixtures.

Implement short OS-locked state transactions and durable atomic JSON replacement.
Keep the lock inode stable across state writes. Provide enqueue with idempotency
and FIFO sequence, claim, phase/outcome updates, builder health and maintenance
ownership, cancel, pause/abort and resume. Record the active job and a recovery
journal before a builder mutation. State operations take no dependency on Git or
child processes. Reject corrupt and unknown-version state with actionable errors.

**Accept** · Race-enabled tests cover concurrent submitters, duplicate requests
with matching and mismatched input, pause racing claim, abort racing completion,
queued cancellation, active job identity and exclusive maintenance admission.
Failure before replacing the state file leaves the last successful state readable.
