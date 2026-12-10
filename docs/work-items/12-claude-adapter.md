# XQ-12 · Claude Code adapter

**Input** · [Foundation](01-foundation.md), [classifier](07-command-classifier.md).
**Handoff** · [Installer](11-installer.md) and [binary integration](17-binary-integration.md).

**Own** · `integrations/claude/` and its fixtures.

Provide a repo-local Claude Code pre-command hook for the shell tool. Adapt
command and cwd to the shared classifier and return the client's documented
blocking response with the `xq run` hint. Package the skill destination and hook
configuration changes as a manifest for the installer. Read current official
hook docs for the supported client version. Document setup and known coverage.

**Accept** · Fixtures verify recognized shell commands are blocked, routine and
wrong-repository commands pass, and the adapter does not invoke build commands.
Record minimum tested version and any live-client test left for [19](19-target-mac.md).
