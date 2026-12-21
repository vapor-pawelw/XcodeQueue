# XQ-19 target Mac validation

The recorded job IDs and timings are from 2026-12-11 at XcodeQueue `346a74f`.
An independent full fixture rerun against `0a90a86` reproduced the build, test,
asset, cancellation and hook replay outcomes.
The target application was unavailable on this Mac. The jobs below use disposable
surrogate repositories. They cover linked-worktree submission in both builder
modes, offline LFS gating, real iOS Simulator build and XCTest, cancellation
and restoration, and real Bazel batch builds. Steve is a local stand-in.
Agent interception was exercised with event fixtures against the installed
adapters and the real classifier.

| Component | Version used |
| --- | --- |
| Host | macOS 27.0 (`26A428`), arm64 |
| Xcode | 27.3 beta 2 (`27C5035i`), `DEVELOPER_DIR=/Applications/Xcode-27.3.0-Beta.2.app/Contents/Developer` |
| Simulator | iPhone 17, iOS 27.3 runtime (`24C5049d`), iOS Simulator SDK 27.3 |
| Build and fixture tools | Go 1.26.4, Apple Git 2.50.1 (Apple Git-155), Python 3.14.6 |
| Temporary official tools | Git LFS 3.8.1 darwin/arm64, Bazel 7.6.1 darwin/arm64, OpenCode 2.5.1 darwin/arm64 |
| Local clients and adapters | Claude Code 2.1.330, codex-cli 0.171.0, jq 1.7.1-apple, Node 26.7.0 |

## Reproduce the build and queue checks

From the XcodeQueue checkout, fetch the two temporary tools into a private
directory. The SHA-256 values pin the official release artifacts used here.
Keep the directory until the detached fixture workers have exited.

```sh
tools_dir=$(mktemp -d)
go build -o "$tools_dir/xq" ./cmd/xq
curl -fsSL -o "$tools_dir/lfs.zip" \
  https://github.com/git-lfs/git-lfs/releases/download/v3.8.1/git-lfs-darwin-arm64-v3.8.1.zip
curl -fsSL -o "$tools_dir/bazel" \
  https://releases.bazel.build/7.6.1/release/bazel-7.6.1-darwin-arm64
(
  cd "$tools_dir" || exit
  printf '%s\n' \
    '0ba10e897e0496412cd86eacaed4ed554c97ddc29bc5c709d28faa5eaaa2222c  lfs.zip' \
    '45cca81a839d7495258b19ee8371c7b891f350586ef37b9940f7b531eb654cc8  bazel' |
    shasum -a 256 -c &&
  unzip -q lfs.zip &&
  chmod +x bazel
) || exit 1
python3 -u docs/validation/target-mac-fixture.py \
  --xq "$tools_dir/xq" \
  --git-lfs "$tools_dir/git-lfs-3.8.1/git-lfs" \
  --bazel "$tools_dir/bazel"
```

[The fixture](target-mac-fixture.py) emits the exact submissions, job statuses,
tool output and paths. It retains the private fixture directory and deletes
only the one simulator UUID it creates. It uses a fresh `HOME`, `TMPDIR`,
queue state, per-mode DerivedData and Bazel output bases. The Objective-C
Xcode project contains app target `Probe`, scheme `Probe` and unit test
`ProbeTests/testUsesLocalCommit`. It builds with generated Info.plists,
signing disabled and no external dependencies. The shell phase is a no-op
during normal builds and writes a bounded heartbeat only when
`XQ19_TICKS` is supplied. The Bazel fixture has workspace `xq19` and targets
`//:probe` and `//:cancel_probe`.

Each submission starts in `task/App` in a linked worktree with a local-only
commit and an uncommitted edit to the same header. The XCTest checks the
value in the local commit. The builder reads from its own `App` directory.
The dedicated builder starts and restores detached at the base SHA. The
main-worktree builder starts and restores on `refs/heads/main` in its
disposable checkout. After verified restoration, the script checks that the
builder is clean, the task edit and ignored main-worktree file are intact,
the job pins are released, and `ready_to_edit` becomes true on pause.

Git LFS uses `git lfs install --local --skip-smudge --skip-repo` and
`git lfs track Vendor/payload.bin`. The real clean filter puts the 34-byte
fixture payload into the common Git object cache and writes a valid v1 LFS
pointer into the index. The OID is
`9888a5816a2075f2716d55b0e3869fb7c1caa9a7beb2ea453dcb8cf9164f0eca`.
In both cached task worktrees,
`git show HEAD:Vendor/payload.bin | git lfs pointer --check --strict --stdin`
returned exit 0.
`xq` checks the committed pointer and materializes the cached bytes
before launching `/usr/bin/shasum -a 256 ../Vendor/payload.bin`. Both modes
returned the expected SHA-256. The builder showed the exact pointer bytes
again after restoration. In each mode a separate repository had its object
removed after commit, before registration. Those jobs returned wait exit 1,
`assets_missing` and `missing_lfs_object` for the expected path and OID,
with no start timestamp, log or launch marker. The missing builders restored
cleanly and kept the pointer.

### Xcode, LFS and Bazel results

The final fixture run used simulator UUID
`A14CA998-5800-4E85-8B28-52A26E692479`. It was deleted after the run. Paths
below are relative to the printed fixture root
`/private/var/folders/z8/p_wv8fhj5vz_y5t9bd_c1vwc0000gp/T/xq19-h2_j7lrj`.

| Fixture | Base SHA | Local task SHA |
| --- | --- | --- |
| Dedicated, cached | `25597e87db3162b43593c12c9e6bb434ad752ad9` | `99ab4482e39598642795b8be25ff6bc1fd6c195a` |
| Dedicated, missing | `9ad89af1a69373e64ae797afdb913be1c8562348` | `b6996962dde1e95a30767c6425502ea898f628c9` |
| Main worktree, cached | `5cb20a2253d1a07393d3d81207ee4318c1ef4b26` | `2c4d9bcfa74e1841b0103b17410ada27b5f8b78e` |
| Main worktree, missing | `9951a6dc91cd867279ce78e1093cad302b4a8fe0` | `d53e8ec729e9445c7156bd837531f655bee8694a` |

| Check | Dedicated job | Main-worktree job |
| --- | --- | --- |
| Cached Vendor SHA-256 | `job-NM57ZZ5DDFH4PS53F2N6FUXI33` | `job-7IDKF3RQIJG2XVPDUKKTQTOOKI` |
| Missing-Vendor gate | `job-6CZDB6MNY54MWKTUY7MYLUXJ6R` | `job-T3PT2MNLCWBG6VSX7QLYT4KZ5M` |
| Xcode build, fresh DerivedData | `job-TIX5K23LEENUUSAFBIHYQ6X6SH`, 1.168 s | `job-3FUNHSC6FJUYYEZX7AEFIGONHL`, 1.117 s |
| Xcode repeat, same DerivedData | `job-Z477DRWHN47IWIWB6IYGSMXLBF`, 1.115 s | `job-47DP25HCZFLJODDILL5AB44NEA`, 1.071 s |
| XCTest, 1 passed | `job-3U27VEKLWNISWT2CUKASLXB3UW`, 9.872 s | `job-GRVOYE5UOA2WE473DQARGIUA7E`, 7.631 s |
| Xcode cancel during build phase | `job-JFCINDJDK35T65IBU2HIT5BZHP` | `job-VCYZPLDU62PNSYDB5P6JGWNDKN` |
| Xcode build after cancellation | `job-4RELTKZ53H62BUAYC4QF57F3ZH`, 1.043 s | `job-E6RG6E67IXTWMDXJU3S6IWFSJV`, 1.005 s |
| Steve stand-in argv and working directory, two runs | `job-KNCG7VBTQPR57QFFBI6YOK6ISA`, `job-JVKUIZ7I36DROFAGPQXYPJFLID` | `job-5JIJHS6X4FVCRHGITYCVVT6MDZ`, `job-LCN5DEMD6PXAKE7TSMPE2PRL3N` |
| Bazel `info workspace` and `info output_base` | `job-6O7QQBM2ZEQQRVYKDJBQOP2J5B`, `job-N4F3ZN5XBCG7YF3RAYV6XVTOTW` | `job-C4PISYUOL5W4DFUFOCPTTWTOUD`, `job-Z6O4A4K6N6RYIZETS5HNIEAL6U` |
| Bazel `build //:probe` | `job-2WTKCKF7XFTEGA7WBXYL4KVSCY` | `job-FUAWRUUDLYIVYA7FQIJ2M3RCG5` |
| Cancel with daemon-tool name detected | Steve stand-in `job-4JBAQP44SEE3A7YDVXN3CISL33` | Real Bazel `job-4V27SJVAQJMBHSMTRNRSKBRQNT` |

The successful jobs returned exit 0. The build timings are queue
`run_seconds`, which measure the child process and exclude admission and
checkout. Both the fresh and repeat Xcode builds compiled `App.m` for arm64
and x86_64 with `generic/platform=iOS Simulator`. The repeated build reused
the DerivedData path. No incremental compilation reuse was observed in this
fixture. The checkout changes `Value.h` between the base and task commits,
which may invalidate compilation between jobs.

Steve printed the literal argument `spaces "quotes" $HOME; *` and the
empty argument in both runs. It reported the same `App` directory in
each run for each builder. Bazel also reported those workspaces. The
private output bases were selected explicitly to keep build outputs outside
the checkouts. `//:probe` built successfully in both modes and produced
`execroot/xq19/bazel-out/darwin_arm64-fastbuild/bin/probe.txt` under each
output base with the content `xq19` followed by a newline.

| Mode | Reported Bazel workspace | Explicitly configured output base |
| --- | --- | --- |
| Dedicated | `home/.local/share/xcodequeue/builders/1b441554831cef535159e2d2108cc4ffd0fadac7a2f7f81157b8325b958beddb/App` | `dedicated-cached/BazelOutput` |
| Main worktree | `main_worktree-cached/repo/App` | `main_worktree-cached/BazelOutput` |

### Cancellation and restoration

- **Xcode restored both builders.** The fixture waited for a live build
  phase to write a heartbeat, then called `xq cancel JOB`. Both jobs
  ended `cancelled` with wait exit 1 and child exit 65. The recorded
  `xcodebuild` and heartbeat PIDs were gone after terminal publication
  (dedicated 62167 and 62241, main 68322 and 68380), with no heartbeat
  writes during the following 3 s. Both Xcode logs reported “The Xcode build
  system has crashed. Build again to continue.” during cancellation. The next
  queued build in each builder succeeded with the same DerivedData. Shared
  service impact on concurrent Xcode sessions was outside this fixture.
- **Steve and Bazel stopped, but checkout restoration was blocked.**
  The Steve stand-in ran `steve build "$ticks"`. The real Bazel 7.6.1
  batch job ran `build --noenable_bzlmod --symlink_prefix=/` with
  `--define=XQ19_TICKS="$ticks" //:cancel_probe`. The two jobs ended
  `cancelled` with wait exit 1. The Steve leader 66085 terminated by
  SIGINT. Bazel leader 76522 exited 8 after interruption and its heartbeat
  PID 76772 was gone. Neither heartbeat changed in the 3 s after the
  terminal result. Both jobs recorded `tool_activity_unverified`. The
  builder status reported `process_unverified`. The builder stayed at
  the affected task SHA and kept the job ref. In each case `xq recover`
  returned exit 1 because no tool-specific check was configured, even
  after the recorded processes exited. The fixture leaves both disposable
  builders in that state so the report can be reproduced.

## Xcode file lists and Interface Builder

Run the [standalone regression](xcode-filelists.py) with full Xcode and
the iOS Simulator SDK. It uses a temporary repository, home, builder and
Derived Data directory. It only compiles and never boots a simulator.

```sh
go build -trimpath -o ./xq ./cmd/xq
python3 docs/validation/xcode-filelists.py --xq ./xq
```

The script creates valid ignored input and output lists in the submitting
checkout. Xcode must report both missing lists in the dedicated builder and
exit 65. The worker adds `xcode_file_list_unreadable` only for matching
errors in the last 200 lines (up to 64 KiB) without a higher-priority
diagnostic. Build output never grants permission to restore a checkout.
The next job prepares both lists inside the builder and runs the same
build. The script checks the copied file, compiled nib, original builder
commit, health and ref cleanup.

On macOS 27 arm64 with Xcode 27.3 beta 2, a cold build on the old worker
left an `ibtoold` after the missing-list error. A separate reproduction
used `44492de`, three concurrent `ibtool --version` calls and the failing
build in one job. All three helpers survived. The updated recheck refused
while they were live. They exited about two minutes later. Verification
then restored that builder and preserved the original failure, code 65 and
log. No fixed lifetime or process name is used to establish completion.

XQ requests direct execution with `IBToolNeverDeque=1` inside queued jobs.
This setting depends on the toolchain. On this host, tracing showed direct
execution for version discovery and each XIB compile. In four alternating
pairs of clean builds with six XIBs and separate Derived Data directories,
the median command duration was 1.08 seconds with a warm shared pool and
2.79 seconds in direct mode. Those are fixture timings. Measure the effect
on the actual workspace, especially if it has many interface files.

## Persistent Bazel servers

A later test on macOS arm64 used the official Bazel 7.6.1, 8.4.2 and
9.0.0 binaries in server mode. At `aa9db1f`, a wrapper around Bazel 7.6.1
returned exit 0 and left a marked JVM in a separate session. The job
succeeded, but the builder stayed blocked with `process_unverified`.
The original `recover` still refused after the JVM's own idle timeout.

Run the regression from the XcodeQueue root. Point `XQ_TEST_BAZEL` at a
local binary named `bazel` or `bazel-VERSION`. Use the actual executable.
The [test](../../tests/e2e/bazel_test.go) uses temporary homes, Git
worktrees, caches and output bases. Only the test fixture sends `shutdown`
to its own servers during cleanup.

```sh
XQ_TEST_BAZEL="$tools_dir/bazel" XQ_E2E_RACE=1 \
  go test -race -count=1 -timeout 15m -run '^Test(BazelIdleServer|BazelBuilderPool|BazelLaterClient|XcodeBazelFailure)$' -v ./tests/e2e
```

The test submits `info --nofetch workspace` directly and through a local
`steve focus` stand-in. The next job reads `server_pid` from the same
running server after the original checkout has been restored. Separate
cases cover a second marked helper, a busy server, two output bases,
disabled idle tasks, a custom JVM option, missing server metadata, natural
server exit, a failed wrapper and cancellation. The warm-server case
runs another command while a wrapper exits successfully. A transient
client finishes during the single automatic retry. A persistent client
keeps the staged checkout and ref until the job-specific recheck succeeds.

The pool case uses a wrapper that passes the worker's
`XQ_BAZEL_OUTPUT_BASE` as `--output_base`. It upgrades a one-builder
queue, runs two overlapping isolated jobs, and verifies that the primary
keeps the original server PID and the second slot gets another server.
The wrapper can opt in without changing `.bazelrc`. For default settings,
[Bazel already derives the output base from the workspace path](https://bazel.build/versions/9.0.0/remote/output-directories).
Use a distinct subdirectory per workspace if one builder contains several.
The queue's automatic output cleanup excludes these persistent caches.

The upgrade case starts a worker from `9cf4d1b` in a full clone. Its
wrapper exits 0 but leaves a helper in the process group. Stopping that
helper produced `tool_activity_unverified` without a recheck token. The
updated CLI offers a token for the existing block, refuses the recheck
while the JVM is busy, then restores the checkout once it can verify idle
activity. Pause survives, the token expires and a subsequent job uses the
same JVM. New workers can verify the idle server at the original exit.
The replacement case runs a later `shutdown` client and starts another
JVM in the same output base. Both the intervening client and the new
server leave the block and the original job ref intact.

[`TestBazelLaterClient`](../../tests/e2e/bazel_later_client_test.go)
reproduces a successful job with a detached service in an isolated
workspace. Another fixture client runs on the same warm JVM and replaces
the client record. After the JVM exits naturally, `ef64175` reports
`marked_non_java`, `no_live_candidates`, `later_or_stale_client` and
`after_exit`. The updated CLI checks the original worker record, refuses
while the startup byte is held and restores the original checkout on
the guarded recheck. The test covers both the released and current
worker. The fixture uses real Bazel and a stand-in for the Xcode service.
Never run another client in a blocked project to reproduce this.

The `retired` and `retired-wrapper` cases let the JVM exit on its own
idle timeout. A general recovery, a stale token, a mismatched directory
and missing startup records all leave the checkout staged. A valid
recheck preserves the manual pause. A job that timed out waiting stays
expired and the remaining job runs once after resume. The wrapper case
uses two builders and hides its custom output directory from the job argv.

A separate Bazel 9.0.0 fixture ran the same sequence in a dedicated builder
and a two-builder pool. It put the installation under `/var/tmp`, where
macOS can report the Java path through `/private/var/tmp`. Resolving both
spellings fixed the first block. The following test wrapper reused the
server and reproduced the helper block independently. These fixtures use
real Bazel with local wrappers, without the target app or its Steve binary.

A separate Bazel 7.6.1 run used two local `genrule` targets. The first
wrote the expected file. The second failed deliberately with exit 1,
kept its failed job outcome and left the checkout available.

An additional macOS arm64 run exercised three real `bazel build` jobs on
each of 7.6.1, 8.4.2 and 9.0.0. A test wrapper selected the slot's output
base and disabled idle tasks. A Starlark rule used `ctx.actions.write` to
write a file, a changed commit updated the expected content, and a third
job repeated the second input. All nine jobs produced the expected bytes,
restored their builder and released the job ref. Each set of three kept
one JVM. Three `bazel test` jobs per version also returned the expected
codes 0, 3 and 0, with a leftover group helper after each successful
test. All released the checkout and retained the original JVM. These
runs used a small test repository and a stand-in for Steve.

Another test used a successful wrapper that left one group member and
two detached helpers behind. On `e54cbf8` XQ reported a server mismatch
even though the JVM matched its local record. A job-specific recheck
succeeded after both helpers exited. The updated worker ran a real
`bazel test` followed by a queued `bazel build` on 7.6.1, 8.4.2 and 9.0.0.
The build stayed queued after the first helper exited. Once the second
exited, the worker verified the original server, restored the builder
and ran the build without a manual recheck. Both jobs released their
refs and retained the same JVM. A separate fixture in which one helper
started another process kept the slot blocked.

On this Mac, 21 repeated calls to the supervisor's `Inspect` on each warm
server took a median 8.6–9.4 ms per check with idle tasks enabled. The
previous implementation at `89f285a` took 78.8–79.1 ms, including its
fixed 75 ms delay. With idle tasks disabled the previous check refused
all 63 observations. The command check confirmed all 63. These timings
cover process inspection and verification only. The optional CLI fixtures
above check correctness without imposing a performance threshold.

### What XQ can verify

- The supervisor waits for the client and checks the session, process
  group and surviving job processes. After a natural exit it allows up
  to 250 ms for the remaining group members to exit before sending signals.
  The elapsed time alone never clears a slot.
- On a normal exit with extra helpers **outside** the session, the worker
  subscribes to their macOS `NOTE_EXIT` events. It checks kernel start
  times on both sides of registration, including for platform tools with
  a redacted environment. The whole set has up to 10 seconds to exit
  naturally. The worker sends them no signals. It repeats the group and
  job scans before restoring. Where Bazel is involved, it first identifies
  the original servers and requires the same servers and records after
  the wait before contacting Bazel. A new survivor, an unverifiable
  process, or an expired wait keeps the checkout blocked. This additional
  wait never applies to interrupted jobs or manual recovery.
- The supervisor checks the macOS session and process identity, the
  workspace inside the selected builder, embedded JDK, install link,
  server PID and command record. Warm servers from earlier jobs and
  secondary output bases in the same workspace must pass independently.
- XQ uses Bazel's local
  [CommandServer.Run protocol](https://github.com/bazelbuild/bazel/blob/9.0.0/src/main/protobuf/command_server.proto#L29-L48)
  to request `info --nofetch server_pid` with `block_for_lock=false`.
  [Bazel's own command lock](https://github.com/bazelbuild/bazel/blob/9.0.0/src/main/java/com/google/devtools/build/lib/runtime/BlazeCommandDispatcher.java#L196-L225)
  governs the result. The ordinary launcher can start or replace a server
  when startup options differ, so XQ never runs a second Bazel executable
  for this check. It uses no JVM thread names. The local protocol is
  version-dependent. Unexpected responses keep the slot blocked.
- The [local client](../../internal/process/bazelrpc/check.go) uses the
  existing server's private connection record only in memory. It connects
  to a literal loopback address, checks that the original JVM owns the
  listener and accepted socket, and sends a single fixed request on that
  connection. It uses neither a proxy nor a redirect. The response must
  complete successfully with the expected PID. No connection data goes
  into queue state, log messages or command arguments.
- A connected client prevents a request. This matters because
  [Bazel can preempt eligible commands before checking the lock](https://github.com/bazelbuild/bazel/blob/9.0.0/src/main/java/com/google/devtools/build/lib/server/GrpcServerImpl.java#L576-L613).
  After the initial job exit, XQ retries a busy result once after 250 ms,
  with the slot held, only if the servers and processes still match.
  The probe has a shared three-second deadline. A final scan checks that
  the identities are unchanged and there is no active client.
- This is a real Bazel `info` command. It can reset the JVM idle timer
  and replace Bazel's [own command log](https://bazel.build/versions/9.0.0/docs/user-manual#info)
  when enabled. Use `xq logs JOB` to inspect the submitted command.
  `xq status` and the default `xq doctor` do not issue these requests.
  The explicit `doctor --bazel JOB --probe-idle` option can send one.
- The worker records daemon clients seen in the job's process group.
  For a client missed between samples, it checks the verified server's
  workspace and the client record in the original output base. The last
  writer must match the workspace and the launch window. If that PID
  is still alive, XQ checks the process start time and physical working
  directory. This only triggers verification. The server still has to
  answer under its command lock. A stale record from a previous build
  is ignored. Retirement verification also requires the client to be gone.
- The outer command's result stays intact. Scripts can propagate a
  [Bazel build or test failure](https://github.com/bazelbuild/bazel/blob/7.6.1/src/main/java/com/google/devtools/build/lib/util/ExitCode.java)
  or use their own failure codes. XQ never parses shell text to identify
  the client. A failed command needs a matching launch and recorded
  Bazel client to verify a live JVM. After XQ has signalled a leftover
  group member, an empty process scan is insufficient. Every server
  must have existed when the command exited. Cancellation, timeouts,
  signals and incomplete launches cannot use this check. XQ also refuses
  the daemon check for status 8 (a possible Bazel interrupt) and 128–255
  (possible shell signal results).
  XQ cannot exclude a new command started outside the queue after its
  final observation. Keep the builder reserved for queued work.

### Xcode failure with a nested Bazel client

The regression suite covers direct invocations, `zsh -c` and an
`env` plus shell wrapper that maps the failure to 42. A worker from
`c5c628d` reproduces the wrapper block with `escaped_processes` and an
unchanged token. The updated helper inspects the same job, refuses a
busy server, and verifies either the original live server or its retirement.
If the worker's client record disappears after a failed daemon check,
the new block cannot fall back to helper-only recovery.

`TestBazelBetweenSamples` runs with a one-hour sampling interval. A cold
and warm invocation must both reach the command-lock check. An unrelated
command in the same workspace must leave the JVM alone, even if its log
mentions Bazel. Run both tests with a real, local Bazel binary.

```sh
XQ_TEST_BAZEL=/absolute/path/to/bazel go test -count=1 -timeout 10m \
  -run '^(TestBazelBetweenSamples|TestXcodeBazelFailure)$' ./internal/process ./tests/e2e
```

`TestXcodeBazelFailure` runs a real Bazel client and a stand-in for
`xcodebuild test`. Only the upgrade cases hold the fixture's startup
lock to let an older worker record its client. Current workers see
ordinary invocations, including a busy warm server used by a renamed
client. Some cases leave a group member behind after exit 65.
At `fecfd94` XQ reported `tool_activity_unverified` and offered no
recheck. The updated worker restored the checkout after checking an idle
server, both on a cold start and when reusing an earlier job's JVM. A
busy server kept the checkout blocked. The upgrade cases covered the
original idle JVM and a two-builder queue whose server retired with a
custom output base. Rechecks preserved the failed outcome, code 65 and
build output. A separate case lets the server retire during helper
cleanup. The worker must remember the original output base before
waiting, and missing evidence must keep the block intact.

### Native Xcode and Bazel builds

With full Xcode, an iOS Simulator SDK and a local macOS Bazel binary,
run this from the repository root. Set `XQ_TEST_BAZEL` to the absolute
path to the binary. The fixture uses a temporary HOME, Git repository,
linked worktree, builder, DerivedData and Bazel cache. It never boots
a simulator or needs Git LFS.

```sh
tools_dir=$(mktemp -d)
go build -trimpath -o "$tools_dir/xq" ./cmd/xq
python3 docs/validation/target-mac-fixture.py --wrapped-bazel-only \
  --xq "$tools_dir/xq" --bazel "$XQ_TEST_BAZEL" \
  --developer-dir "$(xcode-select -p)"
```

The fixture runs `xcodebuild build-for-testing` through `zsh` twice.
A build phase runs Bazel before Swift compilation. The first job must
fail with exit 65 on an undefined Swift symbol. The next commit fixes
the symbol and must build successfully using the same JVM. Both jobs
must restore the builder without a recheck. The fixture shuts down only
its own Bazel server and prints the private directory it keeps for
inspection. The two builds passed with Xcode 27.3 beta and Bazel 7.6.1
and 9.0.0.

I also ran Xcode 27.3 (27C5035i) and Bazel 9.0.0 on macOS arm64 with a
disposable iOS project. An Xcode build phase ran `bazel info workspace`,
left a group helper behind and failed deliberately. The released CLI
reproduced the interruption message. A targeted recheck with the updated
CLI restored the checkout. With the new worker, verification completed
automatically. Both runs retained the server PID and allowed a queued
successor. This fixture exercises build supervision independently of a
project's test suite.

### Swift Build service lifetime

On Xcode 27.3 beta 2 (27C5035i), two clean builds of the same disposable
Swift package succeeded. With both launch settings set to `NO`, process
samples during compilation showed a separate `SWBBuildService` child of
`xcodebuild`. With `SWIFTBUILD_LAUNCH_IN_PROCESS=YES` and
`XCBUILD_LAUNCH_IN_PROCESS=YES`, samples showed no such child. Compare
only direct children of the test client since an unrelated Xcode session
can have a service of its own.

`TestBazelIdleServer/steve` also leaves a fixture named `SWBBuildService`
outside the command group alongside a real warm JVM. The service must
appear in the redacted refusal and keep the checkout pinned until it exits.

### Finding an output base after the JVM retires

An additional real Xcode fixture used Bazel 9.0.0, an older worker and a
nested `rules_xcodeproj.noindex/build_output_base` inside a disposable
user cache. No workspace symlinks or output-base flags were available
to the queue. After the JVM shut down on its own, `08d3427` reported
`output_base_not_found`. The updated CLI reported `retired_records_match`
without a hint. In a separate build the worker retained the location of
a verified JVM in a custom directory before group cleanup. Both targeted
checks restored the original Git revision, kept Xcode's exit 65 and
allowed the next job to finish.

The `retired` and `remembered` cases of `TestXcodeBazelFailure` cover an
older pool worker with an explicitly scoped cache search and a new
single-builder worker with a private per-job record. These cases and
`busy` passed with local Bazel 7.6.1, 8.4.2 and 9.0.0 binaries.

### Checking a previously blocked checkout

Run the updated binary from the affected repository. `xq doctor` exits
nonzero on a blocked queue. For an eligible completed job it identifies the
numbered job even if the old diagnostic used an internal identifier.
Run `xq status job-N` with that reference, check the source and commit,
and use the printed `recheck` command once. An active process, an
unverified checkout or a stale block prevents release. Check
`xq status --history-limit 0` for current builder health. The original
job diagnostic remains part of history.

A refusal leaves the block token intact. If the original server exits
or a previously unknown location is found, the
[retired-server procedure](../../README.md#after-a-live-server-exits)
allows one follow-up when there is new evidence of retirement.
The agent must verify the original job and token and avoid polling.
`process_unverified` describes the builder block. The associated completed
job can retain its `tool_activity_unverified` diagnostic even after the
builder is healthy.

#### Diagnosing a blocked job without contacting Bazel

Use the job number that **holds the builder**, even if a newer job is
waiting. The report covers eligible completed jobs, including shell
and project wrapper failures. Run the new
binary from a worktree of the same repository or pass its path with
`-C`. The installed helper can stay in place.

```sh
xq -C /path/to/worktree doctor --bazel job-12 --json
```

Start without a hint. For a wrapper's custom cache, append
`--bazel-search-root /known/cache`. If you know the original output base,
you can use `--bazel-output-base /known/base` instead. These mutually
exclusive options apply only after the JVM exits. Do not start a new
client to discover the path.

The report compares the original launch with the job's saved process identity,
inspects the same live candidates as completion, and checks server files and
local socket ownership without connecting. It neither takes the Bazel startup
lock nor issues an `info` request. It rechecks the queue block before returning.
Exit 0 means the observation completed. The server and checkout still need
verification by the exact `recheck` command from `xq status JOB`.

| Field or value | How to interpret it |
| --- | --- |
| `at_exit` | Worker diagnostic. `client_completion` can mean an older worker skipped the server check after stopping a leftover group member. |
| `at_recheck` | Present only on the JSON line attached to a refused Bazel check. The reason for that specific attempt can differ from both `at_exit` and the later `observation`. |
| `log_survivors` | Optional hints from the worker's final notes in the last 200 lines, capped at 64 KiB. Job output can imitate a note. These categories never authorize a release. |
| `exit_log_match` | A marked candidate started during the job and matches the PID and category in the exit note. Missing or truncated notes can omit this hint. The report never includes the PID. |
| `observation` | Current check. Processes may have changed since exit. Inspect every candidate, especially when more than one survived. |
| `source`, `started` | A process inherited this job's marker or was found in the builder. A warm server can predate the job. |
| `marked_non_java` | A surviving process is not the JVM. `server_child` and `persistent_worker_flag` are clues about its role, never evidence of idleness. |
| `later_or_stale_client` | The current startup file cannot establish which client used the output base during the job. Keep the block. |
| `client_record_issue` | `after_exit`, `before_launch`, `file_changed`, `metadata_unavailable`, `not_regular` or `unexpected_link_count`. A later write stays visible even when the independent worker record matches. |
| `worker_record` | `server_identity` includes the observed JVM and startup files. `base_identity` identifies an older worker's output directory and lock. `not_recorded` or `incomplete` cannot establish retirement after a later write. The report contains only the category. |
| `worker_record_unconfirmed`, `retired_server_changed` | The worker's evidence could not be tied to the original job or the same retired JVM. Keep the block. |
| `client_record_offset_ms` | Signed milliseconds from command exit for a later write or from launch for an earlier write. Sub-millisecond differences round toward zero. A write time alone cannot identify its author. |
| `workspace_cwd`, `workspace_root`, `java_path`, `server_cmdline` | The process directory, workspace, JVM executable or launch arguments disagree with the expected layout or record. |
| `server_pid_file`, `server_info_file`, `socket_listener` | XQ cannot match the JVM with its PID file, command endpoint record or listening socket. |
| `client_connected`, `client_present` | Another client or connection is visible. Leave the builder alone. |
| `live_records_match` | The passive identity checks match. No request was made to test the command lock. |
| `no_live_candidates`, `output_base` | The original server may have exited. For eligible tool blocks XQ also reports the result of reading the remaining output-base records. |
| `output_base_not_found` | No matching client in the known locations. For a custom cache, try `--bazel-search-root` with that directory. |
| `hint_unavailable`, `search_root_unavailable` | An explicit location cannot be used. Check the path or omit that option for automatic discovery. |
| `search_incomplete` | The cache exceeds the search budget or cannot be read. Use a narrower cache root or the exact directory. |
| `multiple_output_bases` | Several clients could match. Keep the block and the original records. |
| `location_record_unreadable`, `recorded_base_changed` | The worker's saved location, directory identity or client lock cannot be confirmed. A different path cannot override this. |
| `retired_records_match` | The observed records match the original job. Only a separate, token-checked recheck can restore the checkout. |

Share only the JSON from `doctor --bazel` or the final JSON line of a
refused `recheck`. Both use fixed categories, counts and a numbered job
reference. Keep the rest of stderr, ordinary status, logs, command lines
and server records local. The refusal report reuses the requested location
and requires the same block token before and after the observation. It
does not contact Bazel. If the report is unavailable, the original error
still stands. Never repeat a recheck just to obtain this line.

#### Testing a live command lock while keeping the builder blocked

When a refused recheck is followed by `live_records_match`, the earlier
reason may be unavailable. An operator can explicitly test the command
lock against the **currently observed** JVMs.

```sh
xq -C /path/to/worktree doctor --bazel job-12 --probe-idle --json
```

The report includes the passive fields above and the optional `idle_probe`
field. This mode can update Bazel's own command log. It uses existing XQ
coordination files, verifies the same block under worker ownership and
never asks a worker to stop. It sends at most one nonblocking
`info --nofetch server_pid` request per matched JVM. There is no client
launch, retired-server fallback, checkout restoration or queue update.
The output-base option is mutually exclusive with the live probe.

| `idle_probe` | Interpretation |
| --- | --- |
| `idle_confirmed` | Each original JVM answered and the process checks still matched. This point-in-time result cannot authorize restoration or explain a past refusal by itself. |
| `not_attempted` | Inspect `observation` and the candidates. A surviving process, visible client or missing server can prevent the request. |
| `worker_busy`, `coordination_unavailable` | XQ did not obtain exclusive access using the existing locks. It left the worker and queue alone. |
| `client_connected` | Another client or an occupied command lock prevented verification. |
| `command_disabled`, `command_deadline`, `command_transport` | The request was disabled, exceeded its deadline or could not complete the exchange. |
| Other `command_*` codes | A named response check failed. The report excludes server text, headers and raw response data. |
| A changed process, launch, JVM or record | Keep the block. The original observation could not be confirmed. |

Keep the same limits on sharing as for the passive report. Only a
separately authorized, job-specific recheck can release the checkout,
and it repeats all of its checks. The report itself is never an input
to that decision.

#### When the original JVM has already exited

For a successful job with `tool_activity_unverified` or a failed command
with recorded Bazel activity, only `recheck JOB --if-block TOKEN` can
use the following evidence. A failed command with a daemon block also
requires this targeted check when the server is live. A missing PID file,
elapsed time or empty process list alone never releases the slot.

- XQ matches the original launch journal and the worker's observation of
  a Bazel or Bazelisk client. If a legacy worker recorded only Steve and
  the server has since exited, this check refuses.
- XQ considers the recorded command's output path, the slot output base
  and [Bazel's workspace-derived locations](https://bazel.build/versions/9.0.0/remote/output-directories).
  Bazel 9 [changed the default macOS cache location](https://github.com/bazelbuild/bazel/blob/9.0.0/src/main/cpp/blaze_util_darwin.cc#L90-L125).
  A worker that identifies the live JVM can retain a small private
  `logs/<stored-job-id>.bazel` file on refusal. It binds the launch time,
  canonical directory and filesystem identities of that directory and
  its lock. New records also bind the server directory, the JVM's launch
  file, kernel PID and start time, and the original client PID and write
  time. The file contains no command arguments or server connection data.
- For older jobs XQ checks the `DO_NOT_BUILD_HERE` workspace marker in
  the current user's Bazel caches. This includes nested directories used by
  [rules_xcodeproj](https://github.com/MobileNativeFoundation/rules_xcodeproj/blob/main/xcodeproj/internal/templates/runner.sh#L259).
  Discovery examines at most five levels, 4,096 directories and 32,768
  entries. It skips linked subdirectories, build products and installed
  tools. An explicit search root restricts this lookup to the named
  directory. A matching marker alone cannot establish retirement.
- XQ checks the saved JVM arguments, installation, workspace and last
  client record. An in-window client record can establish use during
  the job. A [later client can overwrite the same file](https://github.com/bazelbuild/bazel/blob/9.0.0/src/main/cpp/blaze_util_posix.cc#L626-L667).
  XQ then requires the original worker's private record from the interval
  between client exit and job finalization. Cache discovery and command
  flags alone cannot establish this binding. The registered directory and
  lock must still have their original filesystem identities.
- For a later write, the server directory and unchanged launch file must
  predate the job's exit. The latest client must match that workspace
  and have stopped. XQ checks PID reuse against the later write, since
  the original exit can predate the new client's start. New worker
  records also require the original JVM to have exited and the server
  directory and launch file to match the recorded identities. With a
  legacy location record, the entire job must have finished before the
  later write. A partial new record cannot use the legacy path.
  The private server directory must reflect cleanup after the client's
  exit with the live [server records](https://github.com/bazelbuild/bazel/blob/9.0.0/src/main/java/com/google/devtools/build/lib/server/GrpcServerImpl.java#L459-L497)
  gone. Another client, a partial record or ambiguous evidence can prevent
  verification. Leave the original cache intact and avoid running Bazel
  in the builder while resolving the block.
- A nonblocking shared lock on [the byte used by Bazel at startup](https://github.com/bazelbuild/bazel/blob/9.0.0/src/main/cpp/blaze_util_posix.cc#L572-L605)
  prevents a cooperating client from starting a server in that output base
  through restoration. This lock does not prove that a running JVM is idle.
  XQ repeats the process and server checks and compares the records under
  the lock. The retired-server check sends no command to Bazel.

These are local observations of Bazel's on-disk format. A later Bazel
version or cache cleanup can make the evidence unavailable. A failed
check keeps the block and the original Git ref. No operation here can
prevent external writes or builds launched in a different output base.

## Agent hooks

I used an isolated home and configuration paths for all three clients.
`claude auth status --text` and `codex login status` returned exit 1 and
reported no login. The temporary OpenCode 2.5.1 binary reported no
authenticated integrations with `opencode auth list --standalone`.
`opencode debug config --standalone` found the fixture's `.opencode`
directory. `opencode plugin list --standalone --print-logs --log-level debug`
logged `loading plugin` for the installed `xcodequeue.js` entrypoint and
returned `No plugins found`. This observed discovery and left completed
activation unverified. The shell route in OpenCode's API is distinct from
the model tool hook this adapter subscribes to. Live model-issued shell and
interactive trust checks remain pending. [OpenCode API](https://opencode.ai/docs/build/api),
[OpenCode server plugin hooks](https://opencode.ai/docs/build/plugins/server/)

For each installed adapter below, the build event returned a denial with
the `xq run` hint and `git status --short` passed. Claude and Codex
returned exit 0 with a `permissionDecision: "deny"` response on build and
empty output on pass. The OpenCode callbacks threw on build and resolved
on pass in both API shapes. All events used the linked worktree's `App`
directory, and the queue had zero jobs after the replay.

To reproduce, use the built `xq` above. To repeat the OpenCode client
prerequisite check, unpack the
[official 2.5.1 archive](https://github.com/anomalyco/opencode/releases/download/v2.5.1/opencode-darwin-arm64.zip)
into a temporary directory after checking SHA-256
`f24bb17c7176a9064827b5098d953583aed4df89b01432ae99abfe3e6068e5ca`
and link its executable into `$probe/bin`.

```sh
probe=$(mktemp -d)
mkdir -p "$probe/home/.codex" "$probe/tmp" "$probe/bin" "$probe/repo"
ln -s "$tools_dir/xq" "$probe/bin/xq"
for name in claude codex node python3; do
  binary=$(command -v "$name") || continue
  ln -s "$binary" "$probe/bin/$name"
done
(
  cd "$probe/repo" || exit
  env -i HOME="$probe/home" TMPDIR="$probe/tmp" \
    PATH="$probe/bin:/usr/bin:/bin:/usr/sbin:/sbin" \
    CLAUDE_CONFIG_DIR="$probe/home/.claude" CODEX_HOME="$probe/home/.codex" \
    XDG_CONFIG_HOME="$probe/home/.config" XDG_DATA_HOME="$probe/home/.local/share" \
    XDG_CACHE_HOME="$probe/home/.cache" /bin/bash
)
```

In that shell, create the fixture and run the installed commands with
their documented hook input. Run the authentication commands above before
the replay to repeat the isolated client checks.

```sh
set -eu
git init -q -b main
git config user.name XQ19
git config user.email xq19@example.invalid
mkdir App
touch App/.keep
git add .
git commit -qm base
xq install all
xq init
git add .
git commit -qm hooks
git worktree add -qb task ../task
cd ../task/App
task=$(git rev-parse --show-toplevel)
cwd=$(pwd -P)
export CLAUDE_PROJECT_DIR="$task"
codex_hook=$(jq -r '.hooks.PreToolUse[0].hooks[0].command' "$task/.codex/hooks.json")
claude_hook=$(jq -r '.hooks.PreToolUse[0].hooks[0].command' "$task/.claude/settings.json")
for command in 'xcodebuild -scheme __xq_hook_probe__ build' 'git status --short'; do
  event=$(jq -nc --arg cwd "$cwd" --arg command "$command" \
    '{hook_event_name:"PreToolUse", tool_name:"Bash", $cwd, tool_input:{$command}}')
  for client in Claude Codex; do
    hook=$claude_hook
    if [ "$client" = Codex ]; then hook=$codex_hook; fi
    result=$(printf '%s\n' "$event" | /bin/sh -c "$hook")
    if [ "$command" = 'git status --short' ]; then
      test -z "$result"
      printf '%s allowed (%s), empty output\n' "$client" "$command"
    else
      printf '%s\n' "$result" | jq -e \
        '.hookSpecificOutput | .permissionDecision == "deny" and (.permissionDecisionReason | contains("xq run"))'
      printf '%s denied (%s): %s\n' "$client" "$command" "$result"
    fi
  done
done
node --input-type=module - "$task" <<'JS'
import assert from "node:assert/strict";
import { pathToFileURL } from "node:url";
const task = process.argv[2];
const { default: plugin } = await import(pathToFileURL(task + "/.opencode/plugins/xcodequeue.js"));
const v1 = await plugin.server({ directory: task });
let v2;
await plugin.setup({
  location: { directory: task },
  tool: { hook: (name, callback) => {
    assert.equal(name, "execute.before");
    v2 = callback;
  } },
});
for (const [label, invoke] of [
  ["V1", command => v1["tool.execute.before"]({ tool: "bash" }, { args: { command, workdir: "App" } })],
  ["V2", command => v2({ tool: "shell", input: { command, workdir: "App" } })],
]) {
  await assert.rejects(() => invoke("xcodebuild -scheme __xq_hook_probe__ build"), /xq run/);
  await assert.doesNotReject(() => invoke("git status --short"));
  console.log("OpenCode", label, "denied xcodebuild with xq run hint and allowed git status");
}
JS
xq status --json | jq -e '.jobs == []'
```

## Acceptance and GUI evidence

- `go test -count=1 -timeout 15m ./...` passed on the base, including
  XQ-18 end-to-end tests in 50.399 s.
- The independent XQ-16 live GUI smoke used the real `xq` binary. Closing
  and reopening the app during a live job preserved the job ID, worker PID,
  child PID and lease, with continuous logs. The confirmation fix was
  independently exercised with real `xq` and merged as `f56d0fd`.
  [GUI smoke instructions](../../gui/README.md#build-and-test).

## Queue timeout regression

At `346a74f`, `job-QXNMFWZ3IBSMXXS5CXND2F2ML4` reached `timed_out` 8.366 s
after admission, when the active job released the builder. On `0a90a86`, the
retest published `wait_timeout` after 1.384 s from admission. The `wait` client
returned exit 1 after 1.473 s. The first job was still `running` and retained
its pin. The second job had no start timestamp and its pin was released.

Run the reproduction with the current `xq` in a fresh temporary Git repository
with an initial commit and an initialized dedicated builder:

```sh
a=$(xq run -- /bin/sleep 8)
n=0
until xq status "$a" --json | jq -e '.job.phase == "running"' >/dev/null; do
  n=$((n + 1))
  [ "$n" -lt 100 ] || exit 1
  sleep 0.05
done
b=$(xq run --wait-timeout 1s -- /usr/bin/true)
rc=0
xq wait "$b" --timeout 5s || rc=$?
[ "$rc" -eq 1 ] || exit 1
xq status "$a" --json
xq status "$b" --json
xq wait "$a" --timeout 12s
```

## Remaining findings and coverage

- **Daemon-tool cancellation can leave the builder blocked.** The server
  check requires a completed client. Cancellation and other interruptions
  still require separate evidence of termination.
- The buyers repository's Xcode and Bazel entry points, Vendor assets,
  generated inputs, local configuration, cache and timing behavior remain
  pending. The synthetic timing measurements apply to `Probe`.
- Model-issued shell events, Claude and Codex trust behavior, OpenCode
  plugin activation and actual enforcement in a model session, and
  authenticated client or login-session exit remain pending. Real Steve
  generation and cancellation with the target project's Bazel configuration
  also remain pending.
