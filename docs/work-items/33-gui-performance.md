# XQ-33 · GUI status performance and reliable refresh

The macOS GUI continues to use the [CLI contract](contract.md) for all queue
state. It reads complete schema v1 and v2 histories, including opaque IDs from
older clients. This change is confined to the Swift core.

## Refresh behavior

- Decode timestamps with immutable ISO 8601 styles for whole and fractional
  seconds. UTC, numeric offsets and up to nine fractional digits are supported.
  Precision after parsing is limited by Foundation `Date`. Check the status
  version before decoding fields, in the same JSON pass.
- Construct the executable URL as a file, avoiding a filesystem probe on the
  main actor. Check the executable, read and decode status and resolve the
  worktree in the background. Switching repositories starts a new read
  immediately and discards late results and errors, including A → B → A
  switches and repositories that both have a `job-1`.
- Pause, Resume, Cancel and Abort withdraw edit clearance before dispatch.
  Keep the last snapshot for context and discard any outstanding poll.
  Concurrent refreshes share one new status read after the command returns,
  even on refusal. A confirmation's preflight cannot substitute for this
  read. Only a successful status can restore clearance.
- Linked worktrees, subdirectories and aliases can share a queue. When
  settings change during a command, load the selected project immediately
  but withhold edit clearance. Once the command returns, discard pending
  reads and request fresh status using the current settings. This also
  rechecks an unrelated project without replaying the command there.
- Poll two seconds after each status read. Slow logs do not delay the next
  status or the completion of a queue command. Restart the polling loop when
  superseding a read so an obsolete filesystem lookup cannot stall it.
  Changing selection or tail length cancels the current log read. Retry
  once for the latest selection, letting the next poll handle further changes.
- Keep only the selected tail. Follow it through the first successful terminal
  read, including an empty result. Retry failures on the next poll. A change
  to final job metadata triggers another read. A new admission with the same
  ID discards old output even if the new log is unavailable. **Refresh Queue**
  (Command-R) also retries completed logs and waits for the selected output.
  If both attempts were cancelled by selection changes, Command-R makes one
  additional read of the current selection.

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
swift test --package-path gui --jobs 2 --filter 'ClientReliabilityTests|QueueRefreshTests|QueueMutationRefreshTests|ViewModelTests'
swift test --package-path gui --jobs 3
swift test --package-path gui --jobs 3 -c release -Xswiftc -warnings-as-errors
swift test --package-path gui --jobs 2 --sanitize thread --filter 'ClientReliabilityTests|QueueRefreshTests|QueueMutationRefreshTests|ViewModelTests|ClientTests'
```

The mutation tests hold the old poll, command and replacement status
independently. At `309f122` a delayed paused poll could survive Resume or
a refused Cancel and leave **Safe to edit** visible without a fresh read.
The tests require two running jobs to appear after the new status, check
that a failed status withholds clearance, and hold five successive log reads
while verifying that automatic status polling continues during each one.

A separate two-slot fixture ran two isolated six-second commands with
`xq` built at `01c8095`. It held the second paused status response through
Resume and checked both running jobs directly with the CLI. At `309f122`
the model still reported **Safe to edit** with zero running jobs. With the
fix it withdrew clearance during Resume and reported both running jobs
after a third status read. Both slots returned to healthy idle state.

The linked-worktree check held Resume in the main worktree, selected a
linked worktree and read the same paused queue. At `43558b2` the linked
view granted clearance and kept it after Resume despite two running jobs.
It now shows the queued jobs while withholding clearance, then reads status
again in the linked worktree before Resume returns.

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
