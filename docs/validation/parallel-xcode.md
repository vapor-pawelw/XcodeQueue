# Run two Xcode builds on a disposable project

Use [parallel-xcode.py](parallel-xcode.py) to check a local installation on a
Mac with Xcode, the iOS Simulator SDK, Git LFS and Python 3.9 or later. This
test builds against a generic destination. It never creates or starts a
simulator. It needs no project checkout, network remote or Apple signing team.

From the XcodeQueue source directory, with the Xcode you normally use selected,
run the following commands. Set `DEVELOPER_DIR` if you keep several versions of
Xcode installed.

```sh
tools=$(mktemp -d)
go build -trimpath -o "$tools/xq" ./cmd/xq
python3 -I -u docs/validation/parallel-xcode.py \
  --xq "$tools/xq" --git-lfs "$(command -v git-lfs)" --runs 3
```

You can also pass the path to the command in
`XcodeQueue.app/Contents/Helpers/xq`. When both commands are installed on
your PATH, the two path arguments are optional.

## What it checks

Each run creates a private temporary directory with its own HOME, Git
repository, linked task worktree and local LFS cache. It uses the small
Objective-C project from [the Xcode fixture](target-mac-fixture.py).

1. Pause the disposable queue and submit two snapshots with different
   tracked edits and different copies of an explicitly included untracked file.
   Change both files again before resuming.
2. Run the jobs on a single dedicated builder. Each checks both of its
   inputs and the SHA-256 of the Git LFS payload before starting Xcode.
3. Upgrade the same paused queue to two dedicated builders. Submit the same
   workload with `--isolated`. Give each slot separate DerivedData and package
   checkouts. Check that the commands use both slots and that their execution
   intervals overlap.
4. After each pair, verify the original builder commits, clean Git status,
   pointer bytes, task edits, original worktree, LFS object and released pins.
   The final step previews cleanup and leaves the outputs in place by default.

Add `--verify-cleanup` to test deletion inside the disposable pool. The script
checks the exact output directories, writes a new file to invalidate the
preview and verifies that the old approval is refused. It then uses a fresh
preview to remove the two test output directories and checks that history,
logs, checkouts, local edits and the Git LFS object remain intact. This option
requires an `xq` build with guarded cleanup.

## Reading the result

The script prints the temporary directory and saves `summary.csv` there.
`wall_s` is the elapsed time from invoking `xq resume` until the last
`xq wait` returns. It includes checkout, LFS, builds, restoration and client
overhead. Both snapshots are already admitted when the timer starts.
`overlap_s` is the intersection of the two job command intervals reported by
`xq status`. It includes the short input checks. Compilation can still
contend for CPU, memory, disk and Xcode services.

The first pair in each mode starts with fresh output directories. Later
pairs reuse them. The fixture uses an 80 ms poll interval and a 400 ms idle
timeout to keep the run short. Its small input and synthetic edits make it
a check of isolation and overlap. To estimate throughput for a real project,
[measure a representative build](lfs-benchmark.md) on the target Mac.

The temporary directory retains logs and queue state for inspection.
On failure, check the last printed job and the private worker log before
removing anything. Once the disposable queue is idle and the output is no
longer needed, its printed temporary directory can be discarded.
