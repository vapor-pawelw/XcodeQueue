# XcodeQueue GUI (XQ-16)

A small native macOS client for `xq`. It shows queued, running and history jobs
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
scrollback, that Copy puts the job's reference on a private test pasteboard
(the GUI is launched with `XQ_TEST_PASTEBOARD`; your clipboard is never read or
written), and that Cancel Job + confirm runs `xq cancel` and ends `cancelled`:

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

## Setup and agent integration (XQ-20)

A three-page setup (Locations, Queue, Agents) opens on first launch and from the
toolbar's More menu, the empty state, and the banner shown when the repository
has no builder. Move between pages with Back/Continue, the page dots, or a
horizontal two-finger swipe in either direction. Paging only changes the page.
A swipe that starts over an editable field or over the sideways-scrolling raw
`xq` output is left to that control.

- First run appears only for an unconfigured launch: nothing injected through
  `--xq-path`, `--repo`, `XQ_CLI_PATH` or `XQ_REPOSITORY`, no saved settings,
  not previously skipped, no active job. Skipping saves one GUI preference and
  nothing else.
- Claude Code, Codex CLI and OpenCode are detected by file presence in PATH
  (absolute entries only) and conventional home, Homebrew and `/usr` locations.
  Candidates are never executed. Detected clients are pre-selected; every client
  can be selected manually. Detection does not prove hooks are active.
- The selected worktree (main or linked, and the root when a subfolder was
  chosen) is shown before queue setup or installation.
- Queue setup is its own button (`xq init`, or `xq init --use-main-worktree`
  after confirmation). Installation is a separate button per client or for the
  selection and runs one `xq install <claude|codex|opencode>` per client in the
  repository folder (never `all`). Changed and unchanged files, conflicts with
  their resolution, trust steps, and the full stdout/stderr (kept on conflict)
  are shown per client; one client's conflict never blocks the others.
- Tests: `swift test` uses the fake CLI. Set `XQ_BIN=/path/to/xq` to also drive
  the real binary in a temporary home and Git worktrees
  (`go build -o /tmp/xq ./cmd/xq`). Also set `XQ_OLD_BIN` to an xq built before
  durable numbering (commit `3c5475f`) to prove logs, cancel and copied
  references with the opaque ids it returns.

## Job titles, references and history (XQ-22)

- Each job is titled from its argv, for example `xcodebuild test Team App`
  (configuration and simulator name on a second line), `bazel test //app:tests`
  or `ci.sh --lane ios`. Launch wrappers such as `env` and `xcrun` are skipped.
  The full argv stays in the detail, with the full commit, branch and source.
- The public `job-N` reference is shown on every row and in the detail. Its
  copy button, the row's context menu and Command-C on a selected row put that
  text on the clipboard so it can be sent to the agent that submitted the job
  (the agent runs `xq status job-N` in the same repository). The reference is
  always the `id` the active `xq` returned. Current xq returns `job-N`; an
  intentionally older or custom xq may return an opaque id, which is then shown,
  copied and passed to logs and cancel unchanged. Only then is the human
  admission number shown beside it (`#7`, "queue #7" in the detail), never
  used as a command argument.
- A very long command folds to three lines; Show more reveals it in a scrollable
  area of bounded height so diagnostics and output stay visible.
- Branch and short commit are on one line (`Detached HEAD` when there is no
  branch). Completed jobs stay under History with their outcome, exit code,
  diagnostics and captured output.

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
