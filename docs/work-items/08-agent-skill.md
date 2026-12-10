# XQ-08 · Shared workflow skill

**Input** · [Shared contract](contract.md).
**Handoff** · [Installer](11-installer.md) packages these files.

**Own** · `integrations/shared/SKILL.md` and
`integrations/shared/repository-instructions.md`.

Author one portable skill that activates for building, testing, generation and
launching project code in a configured repo. Teach commit-only submission from the
task worktree, `xq run`, status, logs and wait. Include examples for direct tools and
repo wrappers and explain what a missing LFS payload or blocked builder means.
Provide a short managed instruction snippet suitable for the repository's existing
agent instruction file. Let users manage pause, abort and cleanup unless the task
explicitly calls for those actions.

**Accept** · The skill has valid front matter and examples using the contract's
actual commands. A reader can tell what source will be built and how to get the
result. The same content serves Claude Code, Codex and OpenCode.
