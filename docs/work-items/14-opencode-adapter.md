# XQ-14 · OpenCode adapter

**Input** · [Foundation](01-foundation.md), [classifier](07-command-classifier.md).
**Handoff** · [Installer](11-installer.md) and [binary integration](17-binary-integration.md).

**Own** · `integrations/opencode/` and its fixtures.

Provide the repo-local OpenCode plugin for pre-execution checks on the supported
shell tool. Keep command rules in the shared classifier. Adapt the command and
working directory, block recognized direct builds with the `xq run` hint and
package the skill destination and plugin config as a manifest. Verify the supported
plugin API against current official documentation and specify the target version.

**Accept** · Fixtures cover block/pass, linked worktree cwd and existing plugin
configuration. Record compatibility and any live-client test left for
[19](19-target-mac.md).
