# XQ-24 · Clear setup choices and queue empty states

Depends on [23](23-bundled-cli-setup.md) and the [shared contract](contract.md).
Owns the macOS setup and main-window presentation and focused GUI tests.

## Terminal option

- On the Choose page, present Terminal support as an optional action in the setup plan. If selected and the command needs installation, say it will be available in new Terminal windows after clicking **Set Up** on the next page. If deselected, show that it is optional. Before confirmation, skip the missing-install warning for a normal first install.
- Keep truthful installed, unavailable, and conflict states. Distinguish the plan from results. Settings still offers direct installation or repair where applicable. Keep the current permission and write boundaries.

## Main window

- A fresh launch with no repository selected, or a valid repository whose queue has yet to be registered, gets a purposeful empty state with one primary **Set Up…** action. Explain the next step once. Routine setup belongs in the center of the content without an amber diagnostic bar, duplicated actions, or a requirement to choose an executable when the app bundles one.
- Keep real failure diagnostics, including when a last-known queue is shown. Anchor banners immediately below the toolbar and let the content fill the remaining height, including when there is no queue. Keep Settings and alternate ways to reopen setup available in the existing toolbar.
- Keep this a focused change. Match the rest of the app, and preserve the current two-page flow, swipe, setup and recovery behavior.

## Acceptance

- Cover fresh and unregistered states, genuine errors with and without a snapshot, and Terminal selected, deselected and installed copy. Add focused regression coverage where existing tests would miss the behavior.
- Build and run with the bundled CLI and temporary HOME and Git repositories. Verify the empty screen and the Terminal row with the app, ideally capture window-only screenshots of both, and check a genuine diagnostic at a regular and smaller window size. Keep the user's existing preferences and shell files untouched.
- Report the commit, verification results and remaining gaps. No PR is needed.
