# XQ-19 · Target Mac and real repo validation

**Input** · [End-to-end acceptance](18-end-to-end.md). Include [GUI](16-gui.md)
smoke if its build is available.
**Handoff** · [Orchestrator](orchestrator.md) receives the verification record.

**Own** · `docs/validation/target-mac.md`.

On the Mac with `buyers-app-ios`, identify one representative build, a test and
a Vendor/LFS target. Record needed local config, generated inputs, actual Xcode
and Bazel entry points, and relevant agent versions. Start with the dedicated
builder. Verify a local commit from a task worktree, correct LFS payloads, a
missing-payload case using an isolated fixture, repeated build timings, and
cancellation/restoration without continuing build activity. Record the observed
workspace and Bazel output base. Smoke-test the three installed agent hooks with
one intercepted command and one allowed command each. Verify main-worktree mode
in a safe checkout before using it on a live editing workspace.

**Accept** · Record exact commands, target IDs and tool versions, observed outcomes
and remaining gaps. Never treat a synthetic result as a target-repo result.
Leave checks pending if the required Mac, checkout or client version is unavailable.
