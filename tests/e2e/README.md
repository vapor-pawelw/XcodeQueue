# XcodeQueue end-to-end acceptance

These tests build the standalone `xq` binary from `cmd/xq` and drive it as a
user would. Each test uses temporary Git repositories, its own `HOME` and
its own queue. Most jobs use a small Go program, `fixtureprog`, so outputs,
timing and cancellation are predictable. Some scenarios exercise Git,
shell commands and the installed hooks directly.

The [agent routing checks](../../docs/validation/agent-routing.md) run
`TestAccountAgentsAcrossWorktrees`, `TestAccountHookRoutingFailure` and
`TestRoute*` with temporary user settings. They cover later worktrees, multiple
registrations, independent clones, working-directory changes and damaged Git
metadata. `TestInstallerAndHooks` covers the original worktree installation.

## Command

Run the end-to-end suite from the repository root.

```sh
go test -count=1 -timeout 10m ./tests/e2e/
```

| Option | Effect |
| --- | --- |
| `-run 'TestName'` | Run one scenario. |
| `-v` | Print each test with its time. |
| `XQ_E2E_RACE=1` | Build `xq` with `-race`. The fixture sets `GORACE=atexit_sleep_ms=0`. |
| `XQ_TEST_BAZEL=/absolute/path/to/bazel` | Include [persistent server checks](../../docs/validation/target-mac.md#persistent-bazel-servers) using a local Bazel binary and disposable output bases. |
| `XQ_E2E_ARTIFACTS=DIR` | Also write the failure dump of each failed test to `DIR/<test>.txt`. |

Requirements are macOS, Go 1.26 and Git. The Claude adapter needs `jq`
or `plutil`. The Codex and OpenCode adapter checks need `python3` and `node`.
If either is missing, that check is skipped and the skip is logged. Git LFS
and network access are not needed. On other platforms the package exits
without running.

Use a full Git clone to include the released-worker checks at `5ea0939`
and the optional Bazel upgrade check at `9cf4d1b`. The latter reproduces
a successful command that left a helper running, then verifies that the
updated CLI can recheck the original block on the same idle JVM. Archives
and shallow clones skip checks for missing revisions. Use
[`scripts/check.sh`](../../scripts/check.sh) to include the macOS and adapter suites.

`TestDetachedHelpersHoldCheckoutUntilBothExit` keeps a marked helper and
an Apple platform binary alive after the client exits with code 65. It
checks the original pin and checkout after one exits and verifies automatic
restoration only after the other exits. This test needs no Bazel installation.

Run `-run '^Test(BazelIdleServer|BazelBuilderPool|XcodeBazelFailure)$'` with
`XQ_TEST_BAZEL` to include the server fixtures. They exercise the command lock, missing
server metadata, a transient client, multiple output bases and an upgrade
from one builder to two. The `recheck` case also verifies that optional
live probes preserve the block, admission, checkout and JVM, and skip
busy connections and workers. The `draining`, `draining-apple` and `draining-relay` cases check
that two detached helpers can finish naturally and that a new descendant
still prevents checkout restoration. The `retired` and `retired-wrapper` cases let
the original JVM exit on its idle timeout after a successful legacy job
leaves a helper behind. They check pause, a queued deadline, one-time
dispatch and the wrapper's custom base. The wrapper case starts with a
refused live recheck, confirms the same JVM after the extra helper exits,
and verifies the original block and token after the JVM exits. Only the
disposable fixtures ask Bazel to shut down.

`TestXcodeBazelFailure` uses an Xcode stand-in that runs a real Bazel
client and fails directly or through a shell. It checks automatic
verification on new and reused servers, refusal during a competing
command and rechecks of existing blocks written by `fecfd94` and
`c5c628d`. The `busy-warm` case uses a renamed client and a JVM with
an older job's marker. Only the legacy cases hold the startup lock
until the older worker has recorded the client. A busy
server keeps the builder blocked. An idle or verifiably retired server
permits restoring the checkout while preserving the original failure.
The `retired` case uses a scoped cache search for the older worker's
unpublished output path. The `remembered` case checks that a blocked
job keeps its custom location in a private file and that the updated
CLI can use it after the JVM exits without an explicit path. The
`lost-evidence` case lets the JVM retire during the helper wait and
verifies that removal of the client record prevents recovery. To run
real Swift builds, use the [native fixture](../../docs/validation/target-mac.md#native-xcode-and-bazel-builds).

## Isolation

`TestMain` builds `xq` and `fixtureprog` into a temporary directory. Each
test creates the following:

- A temporary root with `HOME`, `TMPDIR`, a `.gitconfig` and a minimal `PATH`.
  The `PATH` adds `HOME/.local/bin` and the directories that hold `python3`,
  `node` and `jq`. No other environment is inherited.
- A copy of `xq` in `HOME/.local/bin`. It runs from the temporary
  repositories, outside the source tree.
- A main worktree (`repo`), a linked task worktree (`task`, branch
  `task`), and an unrelated repository (`other`). Queue state and dedicated
  builders go under the temporary `HOME`.
- A barrier directory and short worker timings: `XQ_TEST_POLL_INTERVAL=20ms`,
  `XQ_TEST_CANCEL_POLL_INTERVAL=20ms`, `XQ_TEST_RECHECK_INTERVAL=100ms` and
  `XQ_TEST_IDLE_TIMEOUT=500ms`.

Each `xq` and `git` invocation has a 60s timeout. Each polled condition has
a 30s timeout. Assertions that something does not happen wait 600ms,
which is many worker poll and recheck intervals. The pause handoff test
also holds the `claimed` barrier, so a claim leaves a marker file.

Teardown runs before the temporary directory is removed:

1. If the test failed, log the evidence: the `xq` transcript with arguments,
   exit codes, stdout and stderr, `xq status --json`, `xq doctor`,
   `state.json`, `worker.log`, `worker.pid`, job logs and launch records, Git
   status and history of each checkout, queue refs, `git worktree list`,
   evidence and barrier files, and processes that reference the fixture.
2. Create every release file and remove every barrier hold.
3. Require the worker to exit on its own. Fail the test if a worker or
   fixture process remains, then kill it.

## Scenarios

Each test asserts the visible CLI output and exit status. It also asserts
the final Git state of the builder and task worktree, the queue refs,
and the process state where it matters.

| Brief item | Test | Checks |
| --- | --- | --- |
| Default mode, XQ-17 acceptance path | `TestDedicatedBuilderLifecycle` | `init` paths under `HOME` and repeat `init`. `run` from `task/app` prints the job ID, the selected commit and an exclusion notice. The child gets the exact argv, with spaces, quotes, `$HOME;…*` and an empty argument, and no shell runs. The child runs in `builder/app` with `XQ_JOB_ID`. It reads the committed content and not the staged, unstaged or untracked edits. `wait`, `logs`, status JSON fields with UTC timestamps in order, plain status. A `--request-id` replay returns the same job and does not rerun it. Different input is refused. At the end the builder is restored to its detached base and is clean. The task and main worktrees keep their edits. No refs remain and the worker exits. |
| Main worktree mode | `TestMainWorktreeMode` | `init --use-main-worktree` and its rerun. A dedicated `init` is refused with the existing mode. The worktree is detached at the job commit while the job runs. `pause` keeps the running job and `ready_to_edit` stays false. After the job, `ready_to_edit` is true and the checkout is back on `refs/heads/main` with an ignored user file intact. `resume`. |
| Pinned local commit | `TestPinnedLocalCommit` | The job is queued while paused. Then the task branch is reset, reflogs are expired and `gc --prune=now` runs. The queue ref keeps the commit and the job runs its content. The ref is released afterward. |
| Optional worktree snapshot | `TestSnapshotSubmission` | A linked worktree submits a staged/unstaged split, deletion and explicit untracked file. The child reads the captured bytes after another edit and Git pruning. The default submission still reads HEAD. The test checks rejected includes, numbered references, unchanged caller state, conflict on changed source, and replay after pin release and pruning. |
| FIFO with simultaneous submitters | `TestFIFOWithSimultaneousSubmitters` | 10 concurrent `xq run` clients from two worktrees. Two of them share a `--request-id` and receive one job. Status lists `job-1` through `job-9` in sequence order. The order log shows runs that never overlap, in that same order. |
| Durable job references | `TestNumberedReferencesSurviveWorkerRestart` | A request seeded under a legacy ID keeps `job-1` on retry. Both references reach its status and logs. A new worker and clients in both worktrees keep counting. An unrelated repository starts at `job-1`. |
| Detached clients, wait timeouts | `TestDetachedClientsAndTimeouts` | Submitters exit before their jobs run. `wait --timeout 200ms` exits 124 and the job keeps running. A `wait` client killed with SIGKILL does not affect the job. A `--wait-timeout` job ends `timed_out` with `wait_timeout` and releases its pin while the active job still holds the builder. `xq wait` returns that result before the active job finishes. A `--run-timeout 300ms` child is signalled and stopped, and ends `timed_out`. While paused, a waiting job expires without a claim. The builder is restored. |
| Pause at handoff | `TestPauseAtHandoff` | Job A is held at the `restore` barrier, in phase `restoring`. `pause` runs, then the hold is released. A succeeds, `ready_to_edit` becomes true, and B stays queued with no claim marker. B runs after `resume`. |
| Abort with a job waiting | `TestAbortWithJobWaiting` | The test first confirms that A is `running` with its child started and B is `queued`. `pause --abort` names A. A is `cancelled`, its child was signalled and is gone, the builder is restored and A's ref is released. A second `pause --abort` while idle cancels nothing. B keeps its ref, stays queued while paused and succeeds after `resume`. |
| Cancellation during staging | `TestCancelDuringStagingAndWhileQueued` | A job is held at the `staged` barrier with the builder detached at its commit. `cancel` requests cancellation and the job ends `cancelled` without a launch. The builder is restored and the ref released. Cancelling a queued job takes effect at once and releases its ref. Cancelling an unknown job is refused. A later job succeeds. |
| Worker death | `TestWorkerDeathKeepsBuilderBlocked` | SIGKILL hits the worker only after `state.json` journals the child's PID. The child survives. A new submission starts a worker that records `process_live` and marks A `failed`/`worker_interrupted`. B stays queued. The builder stays at A's commit and A's ref is kept. `recover` and `doctor --json` refuse without signalling the child. After the child exits, `recover` succeeds, B runs, the builder is restored and the refs are released. |
| Unsafe restore | `TestUnsafeRestorePreservesUserEdit`, `TestUnsafeRestoreMovedBranch` | Main worktree mode. A tracked file is edited in the builder during a job, or `main` is moved. The builder is blocked with `restore_failed`. The edit, the moved branch, the detached HEAD and the job ref are all kept. A queued job is not dispatched and `recover` and `doctor` refuse. After the user resolves the problem, `recover` restores `main` and the queued job runs. |
| Non-destructive cleanup | `TestCleanIsNonDestructive` | Refused while unpaused and while a job is active. The preview JSON has `schema_version`, `applied`, estimated bytes equal to the sum of the entries, and empty `failures`, and it changes nothing, including `state.json`. Apply deletes only the three registered outputs. A symlink target, the `HOME` Xcode DerivedData, global `.claude`/`.codex`/OpenCode config, `.git/lfs/objects`, task worktree files, an unregistered state sibling, job logs, the builder and the history are all intact. A later job runs. Main worktree mode is refused. |
| Installer and hooks | `TestInstallerAndHooks` | `install all` runs before `init` and merges into an existing `.claude/settings.json` with user hooks. Reruns of `all` and of each target report only `Unchanged` and leave every file byte- and mode-identical with exactly one XcodeQueue hook. Nothing is written to global config under `HOME`. An unknown target exits 2. The configured Claude command (jq and plutil), the configured Codex command (`/bin/sh` → `python3`) and the OpenCode plugin (V1 hook under `node`) call the real classifier in the built binary. A build in a task subdirectory and in the main worktree is denied with an `xq run` hint. `git status`, an `xq run` command, an unrelated repository and a build before registration pass. Hooks create no jobs. |
| Nested `xq run` | `TestNestedRunRefused` | A job runs `xq run` from its `PATH`. The nested client exits nonzero with "already inside a queued job" and prints no job ID. The queue has one job and no refs, the builder is healthy and restored, and the next job gets sequence 2. |

## Snapshot and pool checks

The suite also exercises the following cases. Use a pattern such as
`-run 'TestSnapshot|TestBuilderPool'` to focus on them.

| Area | Expected result |
| --- | --- |
| Snapshot capture | Edits survive later changes and Git pruning. The caller's index, branch and working files remain intact. Submission from a registered builder is refused. |
| Checkout fidelity | A changed checkout filter, an edited input, a missing or changed LFS payload and a reappearing deletion cannot silently change the submitted inputs. Intentional file/directory replacements and case-only renames work. |
| Worker upgrades | An older live worker keeps supervising its jobs. An accepted transition to snapshot storage gives the upgraded worker ownership of dispatch. |
| Pool scheduling | Two isolated jobs can overlap on distinct slots. An exclusive job waits for both slots, and a targeted cancellation affects only the selected job. |
| Pool recovery | Exchanging a builder worktree leaves the replacement untouched. Ongoing Git activity blocks dispatch. A verified slot-local failure can leave a healthy peer usable. |

## Original XQ-18 results

Recorded 2026-12-11 on macOS 27.0 (26A428), arm64, with Go 1.26.4,
Apple Git 2.50.1, jq 1.7.1, Python 3.14.6 and Node 26.7.0.

| Run | Result |
| --- | --- |
| `go test -count=1 -v -timeout 10m ./tests/e2e/` | 14 of 14 pass in 47s. Each test takes 1.8–5.7s. |
| `go test -count=3 -timeout 15m ./tests/e2e/` | Pass in 136s. |
| `XQ_E2E_RACE=1 go test -count=1 -timeout 15m ./tests/e2e/` | Pass in 51s. |
| `go test -count=1 -timeout 15m ./...` | All packages pass. The e2e package runs concurrently with the other suites and passes in 49s. |

These measurements predate the snapshot and pool tests. The current
`TestDetachedClientsAndTimeouts` also requires the waiting job's timeout
and pin release to become visible while the preceding job is still running.

## Limitations

- Use the [parallel build check](../../docs/validation/parallel-xcode.md)
  for real Xcode and Git LFS. The [target Mac report](../../docs/validation/target-mac.md)
  describes real build cancellation, daemon checks and their limitations.
- Worker death is tested after the child's identity is journaled. Apple
  platform binaries hide their environment, which affects process
  inspection before the journal write. That case is covered by
  `TestWorkerDeathBeforeProcessIdentityKeepsBuilderBlocked` in
  `internal/runner`. A worker stopped with SIGTERM is not tested here.
- Snapshot tests exercise local LFS pointers and objects. They do not
  require a running LFS server.
- Agent hooks run with each client's documented event shape and installed
  config, not inside live Claude Code, Codex or OpenCode sessions.
- The 600ms negative-assertion windows assume the worker acts within
  its 20ms poll and 100ms recheck intervals. On a heavily loaded machine
  they may miss a late dispatch, but they cannot report a false failure.
