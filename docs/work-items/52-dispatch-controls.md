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

The app asks Git for its actual worktree root and common directory before
and after reading status. It compares their physical identities again before
dispatch. This catches changes to a linked checkout's primary repository,
including an unchanged marker that now leads to a different project.

## Conditional dispatch

The bundled `xq status --json` includes `queue_token`, even with
`--history-limit 0`. Use the value associated with the selection on screen
for `xq pause --if-queue TOKEN` or `xq resume --if-queue TOKEN`. The CLI
checks the registration inside the transaction that changes dispatch.
A mismatch leaves queued work and pause unchanged. The GUI never retries
a refused action without its guard.

The token is shared across linked worktrees. It depends on the repository,
state directory, builder registration and slot count. Ordinary job progress
and history filtering leave it unchanged. It can repeat if a registration is
recreated with identical values. Keep the physical directory checks as well.
Cancel and Pause uses its own [job-specific guard](42-queued-cancellation.md).

Older CLIs omit the token. The app still verifies the selected worktree and
runs the command from the verified Git root. A checkout change after that
final check can still redirect an older CLI. Use the bundled command for
transactional verification.

## Verification

From the repository root, run the focused CLI and GUI tests with a temporary home.
The fixtures record arguments and working directories, including on refusal.

```sh
(
set -eu
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
go test -count=1 ./tests/e2e -run '^TestDispatchGuardAcrossRepositories$'
export HOME="$tmp" CFFIXED_USER_HOME="$tmp" GIT_CONFIG_GLOBAL=/dev/null
swift test --jobs 2 --package-path gui --scratch-path "$tmp/build" \
  --filter 'QueueDispatchTests|RepositoryTests|QueueMutationRefreshTests|ViewModelTests'
)
```
