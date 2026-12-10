# XQ-17 · Compose the xq binary

**Input** · [Classifier](07-command-classifier.md), [runner](09-runner.md),
[CLI](10-cli.md), [installer](11-installer.md),
[Claude](12-claude-adapter.md), [Codex](13-codex-adapter.md),
[OpenCode](14-opencode-adapter.md), [cleanup](15-cleanup.md).
**Handoff** · [End-to-end tests](18-end-to-end.md), [GUI runtime smoke](16-gui.md).

**Own** · `cmd/xq/`, `integrations/embed.go` and top-level `README.md`.

Wire package handlers into one executable, including internal worker activation
and hook classifier entry points. Package the skill and all adapters with the
binary. Keep CLI flags and JSON compatible with the fixture contract. Document
building the binary, setup in both modes, the basic workflow, and the locations
of state and logs. Route errors to actionable diagnostics without falling back
to a direct build.

**Accept** · Build one binary and run init, run, wait, status, logs, pause, resume,
install and clean preview from a temporary repository without a source-tree
dependency. An installed hook can call the packaged classifier.
