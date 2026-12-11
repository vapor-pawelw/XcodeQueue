# XcodeQueue GUI (XQ-16)

A small native macOS client for `xq`. It shows queued, running and recent jobs
with commit, durations, last-output age, captured output and builder health, and
exposes status, cancel, pause, resume, abort-and-pause (main-worktree mode) and
cleanup preview/apply (dedicated mode).

The GUI holds no queue state and never reads the state directory, locks or
logs itself. Every value comes from `xq status --json` and `xq logs`, and every
control is an `xq` command. Closing the window cannot affect a job, and
reopening it reattaches by polling again.

## Build and test

Requires Xcode (Swift 6 toolchain) and macOS 14+.

```sh
export DEVELOPER_DIR=/Applications/Xcode-27.3.0-Beta.2.app/Contents/Developer  # if not the default
cd gui
swift build
swift test                 # fake-CLI tests, no real xq needed
scripts/build-app.sh       # gui/build/XcodeQueue.app, ad-hoc signed
```

Live smoke with the real `xq` and a temporary repository, driven through macOS
Accessibility (needs Accessibility permission for the terminal). It checks that
Keep Running sends nothing, the log opens at its latest lines and keeps
scrollback, and that Cancel Job + confirm runs `xq cancel` and ends `cancelled`:

```sh
scripts/smoke-cancel.sh    # XQ_BIN / GUI_BIN override the built binaries
```

## Run

Configure the `xq` executable and repository in Settings (gear), or inject them.
Precedence is launch argument, environment, saved preferences, then
`~/.local/bin/xq`, `/opt/homebrew/bin/xq`, `/usr/local/bin/xq`:

```sh
XQ_CLI_PATH=/path/to/xq XQ_REPOSITORY=/path/to/repo build/XcodeQueue.app/Contents/MacOS/XQueueGUI
build/XcodeQueue.app/Contents/MacOS/XQueueGUI --xq-path /path/to/xq --repo /path/to/repo
```

`xq` runs with the repository as its working directory. Arguments are passed as
an array through `Process`; no shell is involved. A missing or non-executable
binary, an unavailable repository folder, a non-zero `xq` exit (stderr is shown),
unreadable output and an unsupported `schema_version` each show a diagnostic
banner. The last good state stays visible during a failure.

## Behavior notes

- "Safe to edit" appears only when `ready_to_edit` is true. Stopping, restoring,
  a blocked builder and "paused but not yet verified" are shown separately, and a
  blocked builder always wins.
- Output age is informational. A running job with no output for 60 s is labelled
  stale; the GUI never cancels because of it.
- Abort-and-pause is a toolbar button in main-worktree mode and a menu item in
  dedicated mode. It and cancelling the active job ask for confirmation.
- Cleanup is offered only for a dedicated builder. The sheet shows the preview
  (`xq clean --json`) and estimated bytes. `--apply` runs only after an explicit
  confirmation of that preview. The CLI stays authoritative for refusals.

## CLI compatibility

The [shared CLI contract](../docs/work-items/contract.md) defines status,
logs, control commands and the cleanup report. The live-binary smoke test
after XQ-17 verifies these interfaces together.

- `xq logs JOB --tail N` writes plain text to stdout.
- `xq clean [--apply] --json` writes
  `{"schema_version":1,"applied":bool,"estimated_bytes":N,"entries":[{"path","bytes","kind"}],"failures":[{"path","message"}]}`.
  Only `estimated_bytes`, `entries[].path` are required in practice; the decoder
  is lenient.
- A refusal (not registered, main-worktree clean, busy builder, ...) is a non-zero
  exit with a human-readable message on stderr.
- `xq pause` / `resume` / `cancel` print nothing the GUI needs; success is exit 0.
- Repository selection is the working directory; there is no `--repo` flag.

`gui/Tests/XQCoreTests/Fixtures` are copies of `testdata/contracts`; a test fails if
they drift.
