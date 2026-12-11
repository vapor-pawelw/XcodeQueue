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
scripts/build-app.sh       # gui/build/XcodeQueue.app, ad-hoc signed, with xq packaged inside
```

`build-app.sh` also builds the Go `cmd/xq` (Go 1.26+) and packages it at
`Contents/Helpers/xq`, signing it with the app. `XQ_BIN=/path/to/xq` packages a
prebuilt binary instead, `CODESIGN_IDENTITY` signs with a real identity (hardened
runtime) and `BUNDLE_ID` sets a throwaway bundle identifier for tests.

Live smoke with the real `xq` and a temporary repository, driven through macOS
Accessibility (needs Accessibility permission for the terminal). It checks that
Keep Running sends nothing, the log opens at its latest lines and keeps
scrollback, and that Cancel Job + confirm runs `xq cancel` and ends `cancelled`:

```sh
scripts/smoke-cancel.sh    # XQ_BIN / GUI_BIN override the built binaries
```

## Which xq the app runs

The app runs the `xq` packaged inside it. Its location is derived from the running
app bundle on every launch and never saved, so moving or renaming the app keeps
working. Precedence for the executable:

1. `--xq-path P` launch argument, then `XQ_CLI_PATH` (development and tests).
2. A custom executable chosen in Settings > Advanced, if it still exists.
3. The bundled `Contents/Helpers/xq` (the default).
4. Only for a bare `swift run` executable with no bundle: `~/.local/bin/xq`,
   `/opt/homebrew/bin/xq`, `/usr/local/bin/xq`.

A saved custom path that has disappeared is skipped: the app uses the bundled copy
and Settings explains it ("The saved xq at ... is missing ..."). Saving settings
forgets the old path. Only an explicitly chosen custom path is ever saved. The
repository comes from `--repo`, `XQ_REPOSITORY` or saved preferences:

```sh
XQ_CLI_PATH=/path/to/xq XQ_REPOSITORY=/path/to/repo build/XcodeQueue.app/Contents/MacOS/XQueueGUI
build/XcodeQueue.app/Contents/MacOS/XQueueGUI --xq-path /path/to/xq --repo /path/to/repo
```

`xq` runs with the repository as its working directory. Arguments are passed as
an array through `Process`; no shell is involved. A missing or non-executable
binary, an unavailable repository folder, a non-zero `xq` exit (stderr is shown),
unreadable output and an unsupported `schema_version` each show a diagnostic
banner. The last good state stays visible during a failure.

## Setup (XQ-23)

Setup opens on first launch and from the toolbar's More menu, the empty state and
the banner shown when the repository has no builder. It has two pages, **Choose**
and **Review**. Move between them with Back/Continue, the page dots or a horizontal
two-finger swipe in either direction. A swipe that starts over an editable field or
sideways-scrolling output is left to that control.

**Choose**: the repository or task worktree, the agent clients (Claude Code, Codex
CLI, OpenCode; detected ones are pre-selected, every client can be selected by
hand) and **Use xq in Terminal**. *Advanced* holds the custom `xq` executable and
the main-worktree builder mode. No executable has to be picked.

**Review**: the queue is read (`xq status --json`, read-only) and the page lists
exactly what **Set Up** will do: create the dedicated builder (default), add the
skill and hooks per chosen client (one `xq install <client>` each, never `all`),
and the Terminal command change. Only that one button writes anything. Opening,
skipping, choosing, paging and swiping never register, install or edit a file. A
run reports each step independently (builder, each client with its conflicts and
trust steps, the Terminal command), then re-reads the queue and the Terminal
command, and the main window adopts the repository at once. A client left in
conflict stays in the plan so it can be retried after the conflict is resolved.

### Terminal command

*Use xq in Terminal* installs a standalone copy of the packaged `xq` and puts it on
PATH for new terminal sessions. No `sudo`, nothing outside your home folder.

- **Copy**: `~/.local/bin/xq`, written atomically with mode 755 from the app's
  bytes (no quarantine attribute carried over), then started once with `--help`; a
  copy that cannot run is not left behind. It does not depend on the app, so the app
  can be moved or deleted. XcodeQueue records what it installed in
  `~/.local/share/xcodequeue/terminal-command.json` (path and SHA-256).
- **Ownership**: the command is replaced only when the file still matches that
  record (a newer app refreshes an older copy). A different program, a symbolic link,
  a directory or a file you edited is reported as a conflict and left alone, and PATH
  is not edited in that case. An identical file without a record is adopted.
- **PATH**: one block is appended (never rewritten) to the file the shell reads:
  `~/.zshenv` for zsh (`$ZDOTDIR` honoured; read by Terminal, scripts and agent
  hooks alike) or the first existing of `~/.bash_profile`, `~/.bash_login`,
  `~/.profile` for bash. If any of the shell's startup files already adds
  `~/.local/bin` to PATH, nothing is edited. Repeating setup changes nothing. Other
  shells (fish, ...) get the copy and a note to add `~/.local/bin` to PATH
  themselves. The login shell comes from the account, not from the app's
  environment. The installer reads `HOME`, as `xq` does.
- **Conflicts with another xq** elsewhere on PATH (for example Homebrew) are shown
  as a note; which one wins in Terminal depends on the PATH order.
- **Missing or stale**: the app always uses its bundled `xq`, so it keeps working
  when the Terminal copy is deleted, outdated or never installed. When XcodeQueue
  installed the command earlier and it is now gone, out of date or off PATH, the
  main window shows a banner with a single **Restore Terminal Command** action (also
  in Settings, with status). Nothing is restored automatically.

Installed hooks call `xq` through PATH, which is why the Terminal command matters
for agents.

### Detection and worktree scope

- Claude Code, Codex CLI and OpenCode are detected by file presence in PATH
  (absolute entries only) and conventional home, Homebrew and `/usr` locations.
  Candidates are never executed. Detection does not prove hooks are active.
- The selected worktree (main or linked, and the root when a subfolder was chosen)
  is shown before anything runs.
- First run appears only for an unconfigured launch: nothing injected through
  `--xq-path`, `--repo`, `XQ_CLI_PATH` or `XQ_REPOSITORY`, no saved repository, not
  previously skipped, no active job. Skipping saves one GUI preference and nothing
  else.

### Tests

`swift test` uses the fake CLI and disposable homes (no real `xq`, HOME or shell
files). Set `XQ_BIN=/path/to/xq` (`go build -o /tmp/xq ./cmd/xq`) to also drive the
real binary, real `zsh`/`bash` login shells and temporary Git worktrees.

`scripts/smoke-bundled-cli.sh` is the live acceptance: it builds the app with the
real `xq`, moves it, launches it with a disposable `HOME`, a PATH without `xq` and a
throwaway bundle identifier, and drives setup through macOS Accessibility. It checks
that nothing is written before **Set Up**, the single PATH edit, the Terminal copy,
the builder and only the chosen integrations (in the selected worktree only), that a
new zsh resolves the same `xq`, that repeating setup changes nothing, that deleting
the Terminal copy leaves the GUI working until the explicit restore, that a stale
saved path falls back to the bundled copy and that the installed copy works with the
app deleted. It also verifies the real home folder was not touched.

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
