# XQ-40 · Switch repositories and worktrees

Builds on the [queue window](16-gui.md), [executable preferences](23-bundled-cli-setup.md)
and [empty states](24-setup-status-ux.md).

## Opening a folder

Use **File > Open Repository…** (⌘O) to choose one folder, or **File > Open
Recent** to return to a previous project or linked worktree. The queue’s
**More** menu offers the same choices. One queue window follows the selected
folder. Settings remains a separate window.

- Remember up to eight folders in the app’s preferences, most recent first.
  Add just enough parent components to distinguish identical folder names.
  Finder aliases and symbolic links to the same folder count once. A pasted
  alias resolves to the working directory used by `xq`. Linked worktrees
  remain distinct even when they share queue state.
- Update history only for an explicit folder change, including a saved
  Settings choice or an applied setup. Opening the app, launch overrides,
  polling, editing a draft and cancelling a picker leave history alone.
  After switching away, explicitly choosing the launch folder in Settings
  saves it for the next launch.
  **Clear Menu** keeps the current repository and executable preferences.
- Keep unavailable volumes in the list. If the selected folder is missing,
  report it and keep the current queue. Reopening the current folder leaves
  the job selection, captured output and history unchanged.
- Finish a sheet, Settings draft or queue control before switching. A running
  build can continue while another folder is displayed. Delayed **Pause**,
  **Resume** and **Cancel and Pause…** actions apply only to the repository
  and executable shown when selected.
- Switching preserves custom executable choices and fallback notices. Only
  the usual status and log reads follow it. An unregistered repository offers
  **Set Up…**.

## Verification

Run `swift test --filter RepositoryTests` from `gui`. Set `XQ_BIN` to a built
`xq` to include switching between real, unregistered Git worktrees. Tests use
temporary folders and isolated preferences.

For a native check, use a throwaway bundle identifier and home. Try ⌘O,
Escape, switching through both menus, a disconnected folder, and **Clear
Menu**. Refocus the queue while a Settings draft is open and verify that
switching stays disabled until the draft closes. Check the same guard during
setup, cleanup and cancellation confirmation. Reopen the app during a build
and check that the saved folder and the running job are still available.
