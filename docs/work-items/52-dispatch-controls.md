# XQ-52 · Keep Pause and Resume on the displayed queue

The toolbar captures the Settings generation, connection and verified Git
worktree when it draws **Pause** or **Resume**. A normal successful poll of
the same worktree keeps the control valid. Changing the repository or xq
executable expires it, even after switching back. A failed poll or a poll
that discovers a different worktree also expires the old control.

Immediately before sending a command, the GUI checks the selected path
against the physical root and Git marker recorded by the displayed status.
If a link now leads to another project, a nested `.git` disappears or the
marker is replaced, the GUI refuses the command and refreshes status. Check
the repository in Settings, refresh the queue and use the new control. A
disconnected queue or a status without a verified worktree disables both
actions.

The GUI runs plain `xq pause` and `xq resume` from the verified root on
current and older CLIs. This also keeps a late redirect of the selected
link from changing the working directory. Neither command checks a queue
identity inside the CLI. Replacing the physical root or changing its Git
marker between the GUI check and CLI discovery can still redirect a command.
The [job-specific guards](42-queued-cancellation.md) are unchanged.

## Verification

From the repository root, run the focused GUI tests with a temporary home.
The fixtures record arguments and working directories, including on refusal.

```sh
(
set -eu
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
export DEVELOPER_DIR=/Applications/Xcode-27.3.0-Beta.2.app/Contents/Developer
export HOME="$tmp" CFFIXED_USER_HOME="$tmp" GIT_CONFIG_GLOBAL=/dev/null
swift test --jobs 2 --package-path gui --scratch-path "$tmp/build" \
  --filter 'QueueDispatchTests|RepositoryTests|QueueMutationRefreshTests|ViewModelTests'
)
```
