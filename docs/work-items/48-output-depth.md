# XQ-48 · Find earlier output

Press Command-F in a job with captured output. Use **Up to 200 lines** in
the output header to request up to **2,000** or **10,000** of the latest
lines. Opening [Find](34-search.md), typing and moving between matches
leave the limit unchanged.

Each read uses `xq logs JOB --tail N` and returns at most **1 MiB**. Long
lines or log rotation can leave earlier diagnostics outside the loaded
text. **No matches** applies only to the text in the pane.

The query stays open while the output reloads. When possible, Find keeps
the current match. Otherwise it shows the first match in the new text.
Use Command-G and Shift-Command-G to move through matches as usual.

**Done** leaves the expanded output available for selection and copying.
The menu stays visible while a larger limit is active. Choose 200 to
reduce it, or select another job to return to 200 automatically. The
choice is never saved. If the queue disconnects, you can still search
any output on screen. The limit menu is disabled until reconnection.

## Verification

From the repository root with full Xcode selected, run the focused tests.

```sh
(
  set -e
  scratch=$(mktemp -d)
  trap 'rm -rf "$scratch"' EXIT
  go build -o "$scratch/xq" ./cmd/xq
  XQ_BIN="$scratch/xq" swift test --package-path gui --jobs 2 \
    --filter 'LogDepthTests|LogSearchTests|deeperOutputFindsCompilerErrorBeforeSummary'
)
```

The real CLI test uses a disposable home and repository. It puts a
compiler error before 250 summary lines, verifies the 200 → 2,000 → 200
reads and checks that an older marker remains beyond the byte limit.
The menu retains the `log-find-scope` accessibility identifier.
