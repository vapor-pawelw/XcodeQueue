# XQ-11 · Project-local integration installer

**Input** · [Foundation](01-foundation.md), [shared skill](08-agent-skill.md).
**Handoff** · [Binary integration](17-binary-integration.md) supplies the three
adapter manifests from [Claude](12-claude-adapter.md), [Codex](13-codex-adapter.md)
and [OpenCode](14-opencode-adapter.md).

**Own** · `internal/install/` and install fixtures.

Implement `xq install <claude|codex|opencode|all>` against supplied manifests.
Copy the one skill into the relevant repo-local destination. Install only owned
hook files and merge owned entries into existing config. Preserve existing
unrelated instructions and settings. Install overlapping shared destinations
only once. Report changed paths, unchanged paths, conflicts and any client trust
step. On custom content conflict, preserve the original and provide a specific
resolution. Follow the [Crit install model](https://github.com/tomasz-tomczyk/crit/blob/main/integrations/README.md#quick-install)
of choosing the target agent explicitly, with repository-local installation as the
initial scope.

**Accept** · Fixture manifests verify one target, all targets, rerun with zero
changes, shared destinations, malformed config and pre-existing custom content.
No global config is edited.
