# XQ-23 · Bundled CLI and streamlined setup

**Input** · [GUI onboarding](20-gui-onboarding.md) and the
[standalone binary](17-binary-integration.md).

**Own** · macOS app packaging, GUI CLI discovery, onboarding, and their tests and
instructions. Coordinate any launcher changes with the integration owner.

Package the same `cmd/xq` binary with the app and make the GUI use it on a fresh
launch when no existing valid executable was explicitly selected. Keep overrides
for development and troubleshooting. A user should be able to set up a repo with
no preinstalled `xq`, Go toolchain or manually selected binary.
If a previously saved custom binary disappears, fall back to the bundled
binary and explain the change in settings. Keep the GUI working if the separate
Terminal installation disappears and offer a single restore action.

Keep the setup concise. Let the user choose a repository, review the detected
agent clients and confirm the proposed setup. Use the dedicated builder default.
Offer installation of the bundled `xq` to a user-local command location and
automatically configure PATH for new sessions through the user's shell settings
where supported. Show the planned change at confirmation. Use idempotent edits,
preserve user content, and report conflicts with existing binaries or settings.
Use the bundled executable for GUI actions even if shell PATH setup fails. Refresh
CLI, queue and integration results after setup. Label the Terminal integration
by its purpose and keep executable paths out of the default flow. Never register or install on a
page swipe. Keep custom binary and other advanced controls out of the default flow.

**Accept** · Build and launch the app with a disposable HOME and no `xq` on PATH.
Complete setup without picking an executable. A new supported shell resolves the
same `xq`, the GUI refreshes the new queue, and selected integrations are present
only in the fixture worktree. Repeating setup does not duplicate PATH edits or
replace a custom executable. Verify the app can be moved before setup and its
installed CLI works independently. Delete the CLI copy only in the disposable
HOME, then verify the GUI keeps working and restores the command explicitly.
Test conflict and unsupported shell behavior.
