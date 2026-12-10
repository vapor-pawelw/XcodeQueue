# XQ-18 · End-to-end acceptance

**Input** · [Integrated binary](17-binary-integration.md).
**Handoff** · [Target Mac verification](19-target-mac.md).

**Own** · `tests/e2e/` and its temporary repo fixtures.

Drive the built CLI from temporary Git repositories and linked worktrees. Use
small test programs for predictable outputs, timing and cancellation. Cover
default and main modes, pinned local commits and excluded edits, FIFO with
simultaneous submitters, detached CLI clients, wait timeouts, pause at handoff,
abort with a job waiting behind it, cancellation during staging, worker death,
unsafe restore, and non-destructive cleanup. Include an installer idempotency
and hook response smoke test. Keep failures isolated and capture state and logs
before fixture teardown.

**Accept** · Document one repeatable command and its results. Assert the visible
CLI outcome and final Git/process state in each safety scenario. Existing repo
worktrees, cache directories, and global agent config are outside the fixtures.
