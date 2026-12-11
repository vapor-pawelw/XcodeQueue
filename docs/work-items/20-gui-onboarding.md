# XQ-20 · GUI onboarding and agent integration installation

**Input** · [GUI](16-gui.md), [Installer](11-installer.md), [CLI contract](contract.md).

**Own** · `gui/` except the job list, job-detail presentation and their tests (XQ-22).

Show a first-run setup to choose the `xq` executable and repository/worktree.
Make the same setup and agent installation available from the existing GUI.
Detect locally available Claude Code, Codex CLI and OpenCode executables
through the inherited PATH and conventional user and Homebrew locations, with
no shell invocation. Recommend detected clients and let the user select any
supported client manually. Availability is a suggestion, not proof of hook
activation. Show the selected worktree before executing the user's explicit
choice. Offer explicit queue setup with the default dedicated builder if the
repository is not registered, leaving a separate action for agent integration.
Let the user move between onboarding pages with a horizontal trackpad swipe
in either direction. Keep Back and Continue available. Page changes must not
initiate builder setup or installation.

Run the existing `xq install <target>` through the GUI's CLI client. Report
changed files, conflicts and trust steps from CLI output. Preserve partial
results and continue offering independent client choices. Do not write agent
configuration or register a builder merely by opening or skipping onboarding.

**Accept** · Verify first launch, reopening setup, client detection with and
without PATH entries, manual selection, argument arrays, conflict handling,
left and right page navigation, and idempotent installation from the GUI into
the selected temporary worktree.
