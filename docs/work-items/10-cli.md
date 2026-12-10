# XQ-10 · Core CLI

**Input** · [Registration](02-setup-and-source.md), [store](03-durable-state.md);
use the [shared contract](contract.md) and a fake worker port before integration.
**Handoff** · [Binary integration](17-binary-integration.md).

**Own** · `internal/cli/` and CLI tests.

Implement handlers for init, run, status, logs, wait, cancel, pause, resume,
doctor and recover. On submission report the selected commit and excluded edits
and save direct argv with the relative build directory. Coordinate job refs with
durable admission and retry handling so duplicate requests cannot unpin an active
job. Return a job ID promptly. Format human output and versioned JSON. Compute
elapsed values from recorded timestamps. Wait and log tail must remain bounded.
Provide read-only health diagnostics and delegate recovery to the runner port.

**Accept** · Fixture-based tests cover no repository, unregistered repository,
dirty submission, quoted argv, status JSON, timeouts, inspections with no active
worker, cancelled jobs and abort-and-pause intent. CLI checks distinguish job
outcome from builder health.
