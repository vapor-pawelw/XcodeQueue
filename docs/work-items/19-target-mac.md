# XQ-19 · Target Mac and real repo validation

**Input** · [End-to-end acceptance](18-end-to-end.md). Include [GUI](16-gui.md)
smoke if its build is available.
**Handoff** · [Orchestrator](orchestrator.md) receives the verification record.

**Own** · `docs/validation/target-mac.md`.

On the Mac with the target application, identify one representative build, a test and
a Vendor/LFS target. Record needed local config, generated inputs, actual Xcode
and Bazel entry points, and relevant agent versions. Start with the dedicated
builder. Verify a local commit from a task worktree, correct LFS payloads, a
missing-payload case using an isolated fixture, repeated build timings, and
cancellation/restoration without continuing build activity. Record the observed
workspace and Bazel output base. Smoke-test the three installed agent hooks with
one intercepted command and one allowed command each. Verify main-worktree mode
in a safe checkout before using it on a live editing workspace.

When the target application is unavailable, create an isolated, reproducible surrogate
repo on this Mac and exercise both builder modes. Include a linked task worktree
with a local-only commit, a project command run from a repository subdirectory,
and a Vendor asset with a valid LFS pointer. Verify with a locally cached payload
and with the object missing in a separate fixture. Use a minimal Xcode project
with the installed toolchain for build, test and repeat-build checks when the SDK
permits it. Use small Steve/Bazel stand-ins to check direct argv, stable working
directory and cancellation when the real tools are unavailable. Exercise
installed hooks with local clients when possible and with their documented event
fixtures otherwise. Include commands or fixture source needed to reproduce the
surrogate results. Use the GUI against the real `xq` binary if available.

**Accept** · Record exact commands, target IDs and tool versions, observed outcomes
and remaining gaps. Never treat a synthetic result as a target-repo result.
Report which surrogate checks used real tools and which used stand-ins. Leave
repo-specific settings, build behavior and live-client checks pending where the
required checkout or client is unavailable.
