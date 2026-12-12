# XQ-42 · Cancel a job only while it waits

Use `xq cancel job-7 --if-queued` when a decision to cancel applies only to
waiting work. Both numbered references and exact legacy IDs work. Plain
`xq cancel job-7` can still interrupt an active build.

For controls based on a previous read, retain the job’s optional
`control_token` from `xq status --json` or `xq status job-7 --json`. Pass
that exact value back with the original reference. For example, with
`token` set to the value from the displayed job, choose one of these actions.

| Intent | Command |
| --- | --- |
| Cancel this admission only while waiting | `xq cancel job-7 --if-queued --if-job "$token"` |
| Cancel this admission even if active | `xq cancel job-7 --if-job "$token"` |
| Abort this admission only if active and pause dispatch | `xq pause --abort --if-active job-7 --if-job "$token"` |

The CLI resolves the reference to the stored ID. Under the dispatch lock,
the store checks the token against the queue and admission, then checks the
requested phase or active lease before making any change. The token is an
opaque fingerprint of the repository, state directory, stored ID, sequence
and exact admission time. It stays stable through dispatch and across linked
worktrees. It provides no access control. Only nonterminal jobs carry tokens,
and no token is persisted.

A mismatched token, a lost active lease or a failed `--if-queued` check
exits 1 with a diagnostic on stderr. A refusal leaves job state, pause and
the Git pin untouched. The CLI releases the pin after successfully cancelling
a waiting job. Check `xq status job-7` before deciding whether to stop a build.

## GUI behavior

- `xq status --json` advertises `"guarded_cancel": true` for single builders
  and pools. This optional field is independent of
  `guarded_abort`. Presence of a job’s `control_token` enables `--if-job`.
- With the capability, **Cancel Job** sends only the guarded command for
  waiting jobs. A refusal refreshes status and identifies a job that started.
  Stopping it requires a new action and explicit confirmation.
- With missing or false `guarded_cancel`, the GUI warns that cancellation can
  interrupt a build. On confirmation it checks that the same admission is
  still queued and the guard is still unavailable before sending plain
  `cancel`. With a phase guard alone, the GUI rechecks admission before
  sending `--if-queued`. A refused guard never retries with weaker options.
- The GUI records the physical worktree and Git marker when reading status.
  It re-resolves the selected path immediately before a job control, including
  after a confirmation read, and launches from the original physical root.
  An unverified worktree disables job controls. Current xq also checks the
  original token inside the mutation even if CLI discovery sees a different
  queue. Older CLIs cannot atomically verify admission or a last-moment change
  of the physical checkout. Without a phase guard, dispatch can still race a
  confirmed legacy cancellation.
- A repository or executable switch, or a failed queue read, expires captured
  controls and pending confirmations. A failed poll alone leaves an already
  launched command’s result visible on the same target after reconnection.

When integrating with polling or repository switching, capture
`model.cancelAction(for: job)` when the control is drawn, before starting
its button task. Preserve `queueWithWorktree()` and `QueueSnapshot.controlWorktree`
when integrating status reads. Keep a fresh read after a cancellation even
when a poll started before the command is still running.

## Verification

Run the following from the repository root with a disposable home. The Swift
tests drive the model and real CLI processes in temporary Git repositories.
They require no GUI launch.

```sh
(
set -eu
export DEVELOPER_DIR=/Applications/Xcode-27.3.0-Beta.2.app/Contents/Developer
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
export HOME="$tmp" CFFIXED_USER_HOME="$tmp" GIT_CONFIG_GLOBAL=/dev/null
go test -p 3 -race ./internal/store ./internal/cli ./internal/model
XQ_E2E_RACE=1 go test -p 3 -run 'Test(CancelDuringStagingAndWhileQueued|BuilderPoolConcurrencyAndControls|PauseAtHandoff|AbortWithJobWaiting)$' ./tests/e2e
go build -o "$tmp/xq" ./cmd/xq
for rev in 8bc2a52 3c5475f; do
  mkdir "$tmp/$rev"
  git archive "$rev" | tar -xf - -C "$tmp/$rev"
  (cd "$tmp/$rev" && go build -o "$tmp/xq-$rev" ./cmd/xq)
done
XQ_BIN="$tmp/xq" XQ_PRE_GUARD_BIN="$tmp/xq-8bc2a52" XQ_OLD_BIN="$tmp/xq-3c5475f" \
  swift test --jobs 3 --package-path gui --scratch-path "$tmp/build" \
  --filter 'QueuedCancellationTests|RealXQReferenceTests|ViewModelTests|JobPresentationTests|HistoryAndReferenceFlowTests|ClientTests'
)
```
