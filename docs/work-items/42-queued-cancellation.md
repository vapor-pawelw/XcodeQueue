# XQ-42 · Cancel a job only while it waits

Use `xq cancel job-7 --if-queued` when a decision to cancel applies only to
waiting work. Both numbered references and exact legacy IDs work. Plain
`xq cancel job-7` can still interrupt an active build.

The CLI resolves the reference to the stored ID. Under the same lock used
for dispatch, `CancelIfQueued` checks the current phase and finalizes a waiting
job. The CLI then releases its Git pin. If a worker claimed the job first or
it already finished, the command exits 1 with a diagnostic on stderr. It
changes no queue state and leaves the pin alone. Check `xq status job-7`
before deciding whether to stop a build.

## GUI behavior

- `xq status --json` advertises `"guarded_cancel": true` for single builders
  and pools. This optional field is independent of
  `guarded_abort`. Job status and durable state formats stay unchanged.
- With the capability, **Cancel Job** sends only the guarded command for
  waiting jobs. A refusal refreshes status and identifies a job that started.
  Stopping it requires a new action and explicit confirmation.
- With a missing or false capability, the GUI warns that cancellation can
  interrupt a build. On confirmation it checks that the same admission is
  still queued and the guard is still unavailable before sending plain
  `cancel`. An older CLI can still dispatch between that read and the command.
  The warning covers that race. A failed guarded command never retries as
  plain `cancel`.
- A repository or executable switch, or a failed queue read, invalidates
  captured cancel controls and pending confirmations. An already launched
  command stays bound to its original working directory.

When integrating with polling or repository switching, capture
`model.cancelAction(for: job)` when the control is drawn, before starting
its button task. Preserve a fresh status read after a cancellation even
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
go test -race ./internal/store ./internal/cli ./internal/model
XQ_E2E_RACE=1 go test -run 'Test(CancelDuringStagingAndWhileQueued|BuilderPoolConcurrencyAndControls)$' ./tests/e2e
go build -o "$tmp/xq" ./cmd/xq
for rev in 8bc2a52 3c5475f; do
  mkdir "$tmp/$rev"
  git archive "$rev" | tar -xf - -C "$tmp/$rev"
  (cd "$tmp/$rev" && go build -o "$tmp/xq-$rev" ./cmd/xq)
done
XQ_BIN="$tmp/xq" XQ_PRE_GUARD_BIN="$tmp/xq-8bc2a52" XQ_OLD_BIN="$tmp/xq-3c5475f" \
  swift test --package-path gui --scratch-path "$tmp/build" \
  --filter 'QueuedCancellationTests|RealXQReferenceTests'
)
```
