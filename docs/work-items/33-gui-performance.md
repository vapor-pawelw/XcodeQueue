# XQ-33 · GUI status performance and reliable refresh

The macOS GUI continues to use the [CLI contract](contract.md) for all queue
state. It reads complete schema v1 and v2 histories, including opaque IDs from
older clients. This change is confined to the Swift core.

## Refresh behavior

- Decode timestamps with immutable ISO 8601 styles for whole and fractional
  seconds. UTC, numeric offsets and up to nine fractional digits are supported.
  Precision after parsing is limited by Foundation `Date`. Check the status
  version before decoding fields, in the same JSON pass.
- Run the full status read, decode and worktree lookup off the main actor.
  Coalesce concurrent refreshes for one settings generation. Changing settings
  starts a new read immediately and discards late results and errors, including
  A → B → A switches and repositories that both have a `job-1`.
- Poll status every two seconds after the previous read finishes. Follow the
  selected job's log until its first successful terminal read, even when that
  read returns an empty log. Keep polling status. Selection, tail length or
  final job metadata changes invalidate the saved output. A failed read is
  retried on the next poll. **Refresh Queue** (Command-R) requests a fresh
  log even for a completed job. Only the selected tail is kept.

## Client limits

The default capture limit for `status --json` and `status JOB --json` is
16 MiB on stdout. Other stdout, including logs, and every stderr stream retain
a 4 MiB limit each. The CLI's own bounded log tail still applies. The runner
continues draining both pipes after reaching a limit. A cut response is
reported before schema probing and a partial log cannot become final output.
These are per-stream byte limits. The decoded history also occupies memory.

The runner launches an argv array directly with `posix_spawn`. The usual
20-second client deadline includes pipe drainage after launch. On timeout,
stop waiting for inherited pipe handles and send TERM only to the direct
client if it is still running. After 200 ms, send KILL if needed and release
the caller. Reap the child on the same serial queue as the signals. Superseded
status and log reads use the same stop path. Cancelling a Swift task leaves
an in-progress mutation alone. No signal targets a process group or a
detached queue worker.

Finder can start the app without the directory containing `git-lfs`. The
child keeps inherited absolute PATH entries in order and skips duplicates,
relative entries and empty components. With no absolute entries, it starts
with `/usr/bin:/bin:/usr/sbin:/sbin`. Existing directories `$HOME/.local/bin`,
`/opt/homebrew/bin` and `/usr/local/bin` are appended in that order.
`UserHome` honors an injected HOME. No shell is evaluated and
the app environment and shell startup files are unchanged.

## Verification

Run the focused tests from the repository root with a Swift 6 toolchain.
For the full suite, set `XQ_BIN` and `XQ_OLD_BIN` to absolute paths for the
current and legacy binaries.

```sh
swift test --package-path gui --filter 'ClientReliabilityTests|QueueRefreshTests'
swift test --package-path gui
swift test --package-path gui -c release -Xswiftc -warnings-as-errors
swift test --package-path gui --sanitize thread --filter 'ClientReliabilityTests|QueueRefreshTests|ClientTests'
```

On an Apple silicon Mac with Swift 6.4.4, three paired `swiftc -O` runs gave
a median of 16.00 seconds at `01c8095` and 0.085 seconds after the change for
5,000 jobs (2,642,979 bytes). To reproduce the decode workload, duplicate the
first job from [active.json](../../testdata/contracts/active.json) with unique
`job-N` IDs and sequences 1 through 5,000. Remove `active_job_id` and `phase`,
set `outcome` to `succeeded` and set all six job timestamps to
`2026-12-11T22:08:48.69232Z`. Serialize with `JSONSerialization`, then time
only `XQDecoding.decoder().decode(QueueStatus.self, from: data)`. Host load
affects timings. The tests check correctness without a decode-time threshold.

Disposable client probes also read 10,000 jobs (5,478,088 bytes) and 20,866
asset diagnostics in both queue and job status (about 6.66 MB each). Five
automatic polls of one terminal job produced five status calls and one log
call. In a separate two-slot Git LFS fixture, a system-only PATH reproduced
`slot_unverified` in the CLI. The GUI client found Git LFS under the fixture's
home and reported a healthy pool. These checks exercised the model and CLI
without opening a native window.
