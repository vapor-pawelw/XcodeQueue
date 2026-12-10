# XQ-16 · macOS queue GUI

**Input** · [Foundation](01-foundation.md) CLI fixtures and
[shared CLI contract](contract.md).
**Handoff** · [Target Mac verification](19-target-mac.md).

**Own** · `gui/` and its local build instructions.

Build a small local macOS client that launches `xq` against the user's selected
repository. Display queued, running and recent jobs, commit, duration, last captured
output, logs and builder health. Expose status, cancel, pause and resume. In
main-worktree mode surface abort-and-pause and distinguish stopping/restoring from
safe to edit. In dedicated mode offer cleanup preview with estimated bytes and
confirmation before apply. Inject the CLI executable path for fixtures and allow a
clear diagnostic when the real binary or repository is unavailable.

**Accept** · Exercise active and paused UI, stale output display, main-mode abort,
blocked restore and cleanup confirmation with a fake CLI. Confirm argument arrays
are passed directly. The GUI only reads and controls state via the CLI. After
[binary integration](17-binary-integration.md), close and reopen the GUI during a
job and verify it reattaches without affecting the job.
