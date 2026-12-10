# XQ-07 · Shared hook command classifier

**Input** · [Foundation](01-foundation.md).
**Handoff** · [Claude](12-claude-adapter.md), [Codex](13-codex-adapter.md),
[OpenCode](14-opencode-adapter.md) and [binary integration](17-binary-integration.md).

**Own** · `internal/classifier/` and classification fixtures.

Implement a machine-readable verdict from command text, cwd and repository rules.
Classify supported `xcodebuild`, `bazel`, `steve`, and configured repo scripts
that build, test, generate or launch. Handle common cwd changes, executable paths,
`env` prefixes and compound statements where safely parsed. Preserve normal help,
version, read-only commands and `xq` invocations. Commands outside configured
repos pass. Return an explicit coverage diagnostic for unsupported wrapper syntax
where relevant. Never execute, mutate or auto-rewrite the submitted shell text.

**Accept** · Table-driven fixtures cover direct build/test, quoted args, scripts,
wrappers, pipelines, harmless lookups, unrelated repos and false positives from
quoted strings. Include the expected human-facing redirect for a recognized command.
