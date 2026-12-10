# XQ-13 · Codex adapter

**Input** · [Foundation](01-foundation.md), [classifier](07-command-classifier.md).
**Handoff** · [Installer](11-installer.md) and [binary integration](17-binary-integration.md).

**Own** · `integrations/codex/` and its fixtures.

Provide a repo-local Codex pre-command hook for the supported shell execution
surface. Adapt command and cwd to the shared classifier and return a documented
blocking response with the `xq run` hint. Package the skill destination and hook
config as a manifest. Read current official Codex docs for client-specific setup
and trust requirements. Include a short verification command or procedure.

**Accept** · Fixtures cover recognized build, queued invocation, routine command,
and working directory in a linked worktree. Record client version and trust steps,
plus any live-client test left for [19](19-target-mac.md).
