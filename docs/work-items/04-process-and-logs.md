# XQ-04 · Process supervision and logs

**Input** · [Foundation](01-foundation.md).
**Handoff** · [Runner](09-runner.md).

**Own** · `internal/process/` and its process fixtures.

Launch direct argv in the supplied directory with the documented build environment.
Report a process identity that includes a start discriminator. Expose a launch
handshake so the runner can journal launch and handle interruption before identity
is saved. Capture both streams in bounded private logs and report last output time
on bytes received. Implement run timeout and explicit cancellation with graceful
signal, bounded escalation and confirmed process-group termination. A daemon that
might keep working outside the group must produce an unverified outcome until a
tool-specific check clears it. Preserve successful exit codes and partial output.

**Accept** · Fixtures cover output, no output, failure, a child with descendants,
timeout, cancellation and uncertain termination. Logs remain bounded and retain a
useful tail. Verify macOS signaling and identity or explicitly defer host validation
to [19](19-target-mac.md).
