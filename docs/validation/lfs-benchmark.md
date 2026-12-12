# Git LFS benchmark on the target Mac

Use an up-to-date `xq` and Python 3.9 or later. These commands submit **three
real builds** of local HEAD to an existing queue. To test a disposable project
first, use [the parallel Xcode fixture](parallel-xcode.md).

From the XcodeQueue source directory, build a temporary CLI or use the
[packaged command](../../gui/README.md#which-xq-the-app-runs).

```sh
queue_source="$PWD"
tools=$(mktemp -d)
go build -trimpath -o "$tools/xq" ./cmd/xq
"$tools/xq" --version
```

In that same terminal, change to your usual build directory in a registered
worktree. Replace the sample path, scheme and build arguments.

```sh
cd /path/to/your/project
python3 -I -u "$queue_source/docs/validation/lfs-benchmark.py" \
  --xq "$tools/xq" --runs 3 -- xcodebuild -scheme 'My Scheme' build
```

The script runs each sample through the normal queue and stops on a failed job,
a degraded or blocked builder, or a client wait timeout. The default wait limit
is 7,200 seconds per job. Set `--timeout-seconds` to adjust it. A timeout exits
with status 124 and leaves the admitted job in the queue. The private status
file identifies that job.

The script uses the registered builder and the current `lfs-required-paths`
setting. `all` means the state file was absent at the start. `explicit` includes
an existing empty file, which skips the asset check. Leave the commit and the
required paths setting fixed during a series. The script performs no setup, Git
configuration changes, fetches, or cache flushes. Queue checkout skips LFS
smudging and the asset check uses the local object cache. Use a build invocation
that already works offline for its LFS inputs. The supplied build retains its
ordinary behavior and any network activity it initiates.

Run with the updated binary after any old worker has gone idle and exited. A new
CLI can submit to an already-running old worker. The default idle timeout is 30
seconds after the last job. For a useful comparison, use the same build argv,
commit, builder, LFS setting and comparable system load for each series.
`first` and `repeat` describe run order. Filesystem caches, checkout contents,
and build tool caches can already be warm on the first run.

## Reading the CSV

The script prints the shareable `summary.csv` to stdout and prints the private
report directory on stderr. The CSV contains run order, outcome, builder health,
the initial LFS scope and timings. Raw `xq` status, doctor output and client
messages stay in the private directory. They can contain source paths, SHAs,
argv and diagnostics. Ordinary build logs stay in queue state.

| Column | Measured interval |
| --- | --- |
| `queue_wait_s` | Job admission to the claim for the final attempt, including any earlier attempts that returned to the queue. If an unclaimed job reached a terminal state, admission to that transition. |
| `checkout_s` | Sum of the runner's checkout preflight and staging calls in the measured attempt. Includes the checks Git performs in those calls. |
| `lfs_preflight_s` | Read the required-path setting, discover committed pointers, and verify or materialize the required assets. |
| `child_s` | Actual child launch to the supervisor's observation of leader exit. Descendant cleanup and output draining can continue afterward. |
| `restoration_s` | The runner's bounded checkout restoration call, including verification and any LFS payload normalization Git status requires. |
| `queue_total_s` | Admission to the runner's terminal timestamp before the final state write. Includes time between phases. |
| `client_wall_s` | Monotonic time from invoking `xq run` through return of `xq wait`, including client calls, worker activation and polling. |

Every numeric value is measured and rounded to milliseconds. A blank means the
phase was skipped or its timing was unavailable. The checkout, LFS and
restoration timers use the monotonic clock. The worker emits one diagnostic line
while finalizing a normal attempt in private `worker.log`. The script can also read
the previous segment, `worker.log.1`. Timing lines contain a public job
reference, an admission timestamp and durations. Older workers, a crash or log
rotation can leave those fields unavailable. Measurements for a failed or
cancelled phase cover its work up to return. Queue history remains compatible
with older clients and workers.

## Reproduce the synthetic comparison

The fixture uses 20,866 distinct 4 KiB payloads (81.5 MiB), spread across 64
directories beside 4,096 ordinary source files. It seeds the Git LFS object
store locally, uses genuine v1 pointers, and changes a source file in a linked
task worktree. The child checks the expected SHA-256 for every asset, including
pointer bytes for unselected paths. The dedicated builder returns to its
original commit with clean Git status after each series. Git LFS filters are
disabled in the disposable fixture, so the restoration phase exercises offline
pointer normalization. The safety cases also check partial restoration with a
missing and a same-size corrupt object, a non-LFS repository, a client timeout,
and invocation outside a registered repository.

The baseline `b63ca7c` adds measurement to `6f17a4c` while retaining the original
asset implementation. From the updated XcodeQueue worktree:

```sh
baseline_dir=$(mktemp -d /tmp/xq26-baseline.XXXXXX)
git worktree add --detach "$baseline_dir" b63ca7c
(cd "$baseline_dir" && go build -o /tmp/xq26-before ./cmd/xq)
go build -o /tmp/xq26-after ./cmd/xq
python3 docs/validation/lfs-benchmark-fixture.py --xq /tmp/xq26-before --case large
python3 docs/validation/lfs-benchmark-fixture.py --xq /tmp/xq26-after
```

For asset-only benchmarks, run this command in each XcodeQueue worktree. Use
distinct file prefixes for the baseline and updated profiles.

```sh
go test ./internal/assets -run '^$' -bench '^BenchmarkLFS/' -benchtime=3x -benchmem \
  -cpuprofile /tmp/xq26.cpu -memprofile /tmp/xq26.mem -o /tmp/xq26-assets.test
go tool pprof -top /tmp/xq26-assets.test /tmp/xq26.cpu
go tool pprof -top -alloc_space /tmp/xq26-assets.test /tmp/xq26.mem
```

`discovery` measures Git tree enumeration and pointer parsing. `pointers` starts
each measured preflight with committed pointers in the worktree and a populated
local object store. The reset to pointers is outside the measurement.
`payloads` starts preflight with already materialized files and exercises the
verify-only path. The benchmarks run with normal system cache behavior.

## Synthetic results

Measured on an Apple M5 Pro with macOS 27.0 (26A428), Apple Git 2.50.1,
Go 1.26.4 and Python 3.14.6. Git LFS was unavailable on this machine. The Go
baseline CPU profile was dominated by file syscalls, with `openat` accounting
for about 20.3 seconds of cumulative samples in materialization. The baseline
allocation profile attributed roughly 1,027 MiB of cumulative allocations to
copy buffers in payload verification. That stack dropped out of the updated
allocation profile after reusing one buffer per preflight or restoration.
Materialization also reuses the already open pointer descriptor for the final
byte check and avoids an unlink after a successful rename.

The asset-only figures are means across three iterations. MB/op is decimal
megabytes allocated by Go per operation.

| Scope | Discovery, ms | Preflight starting with pointers, s | Pointer preflight, MB/op | Preflight starting with payloads, s | Payload preflight, MB/op |
| --- | ---: | ---: | ---: | ---: | ---: |
| All 20,866 | 112.6 → 129.0 | 6.106 → 5.403 | 253.0 → 126.0 | 1.104 → 1.082 | 178.4 → 89.3 |
| Explicit 32 | 28.7 → 18.3 | 0.068 → 0.053 | 12.94 → 0.48 | 0.069 → 0.042 | 12.83 → 0.43 |
| Explicit 16,000 | 87.6 → 90.9 | 5.719 → 4.062 | 195.3 → 97.4 | 0.857 → 0.827 | 138.1 → 69.2 |

The queue measurements below show baseline → updated in seconds. Each series
had one first run and two repeats. Repeats report the median. Each queued run
starts from pointers because this fixture restores its checkout after every job.

| Scope | Run | LFS preflight | Restoration | Queue total |
| --- | --- | ---: | ---: | ---: |
| All 20,866 | First | 8.677 → 7.871 | 6.514 → 6.446 | 16.146 → 15.296 |
| All 20,866 | Repeat median | 9.324 → 5.528 | 7.075 → 6.584 | 17.889 → 13.601 |
| Explicit 32 | First | 0.065 → 0.055 | 0.328 → 0.314 | 1.666 → 1.658 |
| Explicit 32 | Repeat median | 0.065 → 0.052 | 0.331 → 0.361 | 1.898 → 1.909 |
| Explicit 16,000 | First | 4.898 → 11.373 | 5.088 → 10.201 | 11.412 → 23.462 |
| Explicit 16,000 | Repeat median | 5.308 → 4.550 | 5.540 → 5.193 | 12.358 → 11.216 |

The first updated 16,000-path run also spent 1.061 seconds in the verification
child compared with 0.464 and 0.533 seconds on its repeats. The cause of the
slower run is unresolved. Repeat medians on the 32-path
series show that savings in the asset check can be smaller than ordinary queue
and checkout variation. Real object sizes, Git LFS filter behavior, local
cache and disk effects, and the actual build's runtime remain to be measured
on the operator's Mac.
