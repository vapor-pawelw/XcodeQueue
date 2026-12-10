# XQ-01 · Foundation

**Input** · [Shared contract](contract.md).
**Handoff** · All Go components, client adapters and [GUI](16-gui.md).

**Own** · `go.mod`, `internal/model/`, `internal/ports/`, `testdata/contracts/`.

Create the Go module and define only types used across packages. Include builder
mode and health, queue/job status, job requests, process identity, saved checkout
and asset diagnostics. Freeze the shared function shapes for repository setup and
pinning, state transactions, the process handle, checkout/restore, assets and worker
activation. Define JSON fixtures for active, idle, paused, stopping and blocked
queues and the installer asset manifest format. Keep OS operations in their owning
packages. Record the Go version and the package map so agents can start independently.

**Accept** · `go test ./...` passes. A fixture round-trips with optional times/exit
code absent, valid JSON examples cover both builder modes, and each seam has an owner
and a concrete input, result and error contract.
