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
scrollback, Copy works through a private test pasteboard, and Cancel Job plus
confirmation runs `xq cancel` and ends `cancelled`.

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
forgets the old path. Only an explicitly chosen custom path is ever saved, together
with a `xq.cliPathChosen` mark.

**Upgrading.** Versions before the bundled copy saved whichever `xq` they found.
A saved path without the mark that is one of the conventional locations above is
treated as that automatic choice: the upgraded app uses its bundled copy, and
Settings says so with two deliberate buttons, **Use <path>** (saved as a real
custom choice from then on) and **Keep the Bundled xq** (forgets it). Until one is
pressed the old path stays saved, so the choice remains offered. Any other saved
path, and any path chosen in this version, is kept as an explicit override.

The repository comes from `--repo`, `XQ_REPOSITORY` or saved preferences:

```sh
XQ_CLI_PATH=/path/to/xq XQ_REPOSITORY=/path/to/repo build/XcodeQueue.app/Contents/MacOS/XQueueGUI
build/XcodeQueue.app/Contents/MacOS/XQueueGUI --xq-path /path/to/xq --repo /path/to/repo
```

`xq` runs with the repository as its working directory. Arguments are passed as
an array through `Process`; no shell is involved. A missing or non-executable
binary, an unavailable repository folder, a non-zero `xq` exit, unreadable
output and an unsupported `schema_version` each show a diagnostic banner.
**Details** includes the original diagnostic for inspection or copying. During
a failed read the last good queue stays visible, with edit safety unverified.

## Setup (XQ-23)

Setup opens on first launch and can be reopened from the queue's More menu or
the empty state when a repository or its builder has yet to be set up. It has two pages, **Choose**
and **Review**. Move between them with Back/Continue, the page dots or a horizontal
two-finger swipe in either direction. A swipe that starts over an editable field or
sideways-scrolling output is left to that control.

**Choose**: the repository or task worktree, the agent clients (Claude Code, Codex
CLI, OpenCode; detected ones are pre-selected, every client can be selected by
hand) and **Use xq in Terminal**. **Advanced** offers a custom `xq` and the
builder choice. New queues default to one dedicated builder. A main-worktree
builder switches the main checkout. Two dedicated builders use extra disk for
a second persistent worktree and leave existing checkouts alone. Only independent
jobs submitted with [`xq run --isolated`](../README.md#run-parallel-builds)
can overlap. Ordinary jobs run one at a time.

**Existing queues** keep their registration. **Use Queue Only** opens a different
registered queue without applying pending changes. To add a second dedicated
builder, pause the queue and wait for checkout verification and worker exit.
Choose **Advanced → Add a second builder**, review and confirm. Setup preserves
history and pending jobs and leaves the queue paused. Resume it explicitly when
ready. Setup cannot convert a main-worktree builder or shrink a pool. The queue
header shows both slots and their jobs. **Details** includes copyable paths,
health and full diagnostics.

For a new pool, setup runs `xq init --builder-pool --if-unregistered`. An
upgrade uses `xq init --builder-pool --if-paused-single`. If the CLI refuses
the request, setup skips the remaining installations and never retries without
the condition. Refresh and review the current queue before trying again.

**Review**: the queue is read (`xq status --json`, read-only) and the page lists
exactly what **Set Up** will do: register or upgrade the chosen builders, add the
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
- **PATH**: one marked block (`# >>> XcodeQueue: put the xq command on PATH >>>`
  ... `# <<< XcodeQueue: xq command <<<`) in each startup file the shell reads for
  new sessions. The block *moves* `~/.local/bin` to the front of PATH (no
  duplicates), so `/usr/local/bin`, Homebrew or another prefix cannot put an older
  `xq` first:
  - zsh: `.zshenv` (every zsh, including scripts and agent hooks) and `.zprofile`,
    which runs after macOS's `/etc/zprofile` has reordered PATH with `path_helper`.
    `$ZDOTDIR` is honoured, including one set inside `~/.zshenv`: then only the
    explicit install or restore runs zsh (in the background, with a time limit) to
    ask where `.zprofile` lives, and keeps the answer for that same `.zshenv`.
    Status checks and the setup preview never run a shell or write anything; until
    zsh has been asked, they describe that `.zprofile` instead of naming a path.
  - bash: the login file bash actually reads (the first readable of
    `~/.bash_profile`, `~/.bash_login`, `~/.profile`; a new `.bash_profile` only
    when none exists) and `~/.bashrc` for interactive non-login shells. The bash
    line is POSIX and bash 3.2 compatible because `.profile` may be read by `sh`.

  The block is appended after existing content, which is never rewritten; a later
  version replaces only the text between its own markers. Existing PATH lines of
  your own are kept as they are. A symbolic link is followed only to a regular file
  you own (dotfiles setups keep working and the link stays); a broken link, a link
  to anything else, a file owned by someone else or a block missing a marker is
  reported and left alone. Repeating setup changes nothing. Other shells (fish, ...)
  get the copy and a note to add `~/.local/bin` to PATH themselves. The login shell
  comes from the account, not from the app's environment. The installer reads
  `HOME`, as `xq` does.
- **Check with real shells**: after installing or restoring, the installer starts
  new shells the way Terminal and agents do (zsh: login interactive, login, plain;
  bash: login interactive, login, interactive) with the system PATH and asks which
  `xq` they find. If something that runs later (for example a `.zshrc` line that
  puts Homebrew first) still wins, the setup reports it as a conflict naming the
  other `xq`, and Settings keeps saying so until a startup file or the command
  changes. XcodeQueue does not edit that setting for you.
- **Another xq** elsewhere on PATH (for example Homebrew) is left alone and named in
  the plan; new shells find `~/.local/bin/xq` first.
- **Failures**: the new copy is written next to the command and started once
  before it takes its place, and the ownership record is written only after that.
  A copy that cannot start changes nothing: a first install leaves no record (so it
  is not later offered as a restore) and an update keeps the working older copy.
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
- Setup resolves symlinks before locating the worktree. Review, all setup
  commands and the saved queue selection use the same physical root. If the
  link or worktree changes, setup stops before the next step. Refresh and
  review the new destination before continuing.
- First run appears only for an unconfigured launch: nothing injected through
  `--xq-path`, `--repo`, `XQ_CLI_PATH` or `XQ_REPOSITORY`, no saved repository, not
  previously skipped, no active job. Skipping saves one GUI preference and nothing
  else.

### Tests

`swift test` uses the fake CLI and disposable homes (no real `xq`, HOME or shell
files). Set `XQ_BIN=/path/to/xq` (`go build -o /tmp/xq ./cmd/xq`) to also drive the
real binary, real `zsh`/`bash` login shells and temporary Git worktrees. Set
`XQ_OLD_BIN` to a binary built from `3c5475f` to exercise logs, cancel and
copied references with the opaque IDs an older CLI returns.

`scripts/smoke-bundled-cli.sh` is the live acceptance: it builds the app with the
real `xq`, moves it, launches it with a disposable `HOME`, a PATH without `xq` and a
throwaway bundle identifier, and drives setup through macOS Accessibility. It checks
that nothing is written before **Set Up**, one PATH block in each of `.zshenv` and
`.zprofile` with the user's own `.zprofile` line kept, the Terminal copy, the builder
and only the chosen integrations (in the selected worktree only), that new zsh
shells (login, login interactive, interactive, plain) resolve the installed `xq`
even though `path_helper` and a Homebrew-style `.zprofile` line put a disposable
prefix with an older `xq` first, that repeating setup changes nothing, that
deleting the Terminal copy leaves the GUI working until the explicit restore, that
a stale saved path and a conventional path saved by an earlier version both give
way to the bundled copy and that the installed copy works with the app deleted. It
also verifies the real home folder was not touched.

## Job titles, references and history (XQ-22)

- Each job is titled from its argv, for example `xcodebuild test Team App`
  (configuration and simulator name on a second line), `bazel test //app:tests`
  or `ci.sh --lane ios`. Launch wrappers such as `env` and `xcrun` are skipped.
- The active job opens when there is no selection. Selecting another job keeps
  that job open across refreshes and phase changes while it remains in the queue.
- The public `job-N` reference is shown on every row and in the detail. Its
  copy button, the row's context menu and Command-C on a selected row put that
  text on the clipboard so it can be sent to the agent that submitted the job
  (the agent runs `xq status job-N` in the same repository). The reference is
  always the `id` the active `xq` returned. Current xq returns `job-N`; an
  intentionally older or custom xq may return an opaque id, which is then shown,
  copied and passed to logs and cancel unchanged. Only then is the human
  admission number shown beside it (`#7`, "queue #7" in the detail), never
  used as a command argument.
- **Job Details** opens a bounded, scrollable area with the complete command,
  branch, commit and source path. Captured output keeps its own scrollback,
  and **Jump to Latest** returns to the tail.
- Branch and short commit are on one line (`Detached HEAD` when there is no
  branch). Completed jobs stay under History with their outcome, exit code,
  diagnostics and captured output.

## Behavior notes

- The queue polls automatically. Use **View > Refresh Queue** or Command-R
  for an immediate read.
- "Safe to edit" appears only when `ready_to_edit` is true. Stopping, restoring,
  a blocked builder and "paused but not yet verified" are shown separately, and a
  blocked builder always wins.
- Output age is informational. The output pane shows when 60 seconds pass
  without a new line from a running job.
- **Cancel and Pause…** is a toolbar button in main-worktree mode and a menu
  item in dedicated mode. Both it and cancelling the active job ask for confirmation.
  The GUI expires the confirmation if it sees a different active job, a
  connection failure, or a switch to another repository or executable.
  Confirming checks the active job again. The bundled xq checks that same job
  inside the transaction that pauses dispatch and requests cancellation.
  With an older xq, the confirmation explains that the queue-wide command
  targets the build active when the command runs.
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
