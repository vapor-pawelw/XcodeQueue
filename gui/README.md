# XcodeQueue for macOS

The app is a window onto your local `xq` queue. Start with **Set Up…**,
choose a Git worktree and review the plan. Closing the window leaves
running jobs alone. On reopening, the app reads fresh status through the
CLI and opens the active job if you have no selection.

## Everyday controls

| To… | Use |
| --- | --- |
| Open a repository | **File → Open Repository…** (⌘O) or **File → Open Recent** |
| Return to setup | **More → Set Up Queue and Agents…** |
| Find a job | Search by title, description, Git branch, saved branch label, command, commit or job reference. Return opens the first match. |
| Follow a branch | Open **Branches** beside Search jobs, or right-click a row and choose **Filter by This Branch**. |
| Group completed jobs | Choose **Branches → Group History by Branch**. Turn it off to restore the timeline. |
| Isolate failures | Use the filter beside the search field. Active jobs stay visible. |
| Find text in output | ⌘F opens Find. Use Return or ⌘G for the next match and add Shift for the previous one. |
| Find compiler messages | Choose **Find Errors** or **Find Warnings** under the magnifying glass in Find. |
| Follow the log again | Choose **Jump to Latest** after scrolling back. |
| Copy a job reference | With a job selected in the sidebar, press ⌘C or use the copy button in the detail. |
| Share build context | Right-click the row and choose **Copy for Agent**. |
| Report a queue problem | **Help → Diagnostic Report… → Copy Report** or open the same report from **More**. |
| Refresh status now | **View → Refresh Queue** (⌘R). |
| Open settings | ⌘, |

**Open Recent** keeps up to eight folders on this Mac, including distinct
linked worktrees. **Clear Menu** clears this list without changing a queue.
The app keeps the chosen CLI when switching projects. Finish a confirmation
or dismiss its sheet before switching.

### Reading a long build

Find examines the lines currently loaded. In the Find bar, choose **200**,
**2,000** or **10,000** lines. Each read is limited to 1 MiB. The depth
returns to 200 when you select another job. Find keeps its query when the
depth changes, and scrollback stays in place as new output arrives. For a
continuous stream in Terminal use `xq logs JOB --follow`.

A very large queue can exceed the app's 16 MiB response limit. The bundled
CLI can retry with the most recent 100 completed jobs and, if necessary,
just the active and queued jobs. The sidebar reports how many older jobs
were omitted. Searches cover the loaded jobs. Press ⌘R to retry full
history or run `xq status JOB --json` in the same repository.

### Copy a diagnostic report

Open the affected repository. For a problem with one build, select that
job first. Choose **More → Diagnostic Report…** or **Help → Diagnostic
Report…** in the main window. Help remains available when the queue
cannot load. Review the JSON and click **Copy Report** to put exactly
that preview on the clipboard. Close and reopen it for a fresh reading.

- `window` describes what was on screen, including the age of the last
  successful refresh. `queue` comes from a new `xq doctor --json` read.
  A short error code takes the place of an unavailable check.
- `queue.blocking_jobs` identifies jobs that still hold a builder. The
  bundled CLI can find them even outside the loaded history. With an older
  custom CLI, selecting the blocking job can help the app inspect it.
- `processes` includes passive `doctor --bazel` observations for eligible
  blocks. `at_exit` is historical. `observation` is the current reading.
  If Bazel's client file changed after exit, `worker_record` describes
  [what the worker saved](../README.md#after-a-live-server-exits).
  Process IDs, timestamps and file identities remain on the Mac.
  A process category from the log is just a hint. Opening the report
  never contacts Bazel, releases a builder or attempts recovery.
- Versions describe the app and the CLI it actually used. Terminal and
  account integration states describe local files. They cannot establish
  which helper a running agent has loaded.

The app shares nothing automatically. Paths, branch names, source commits,
titles, arguments, logs, raw errors and control tokens stay out of the
report. **Copy Details** and **Copy for Agent** serve separate purposes
and can include project-specific information.

## Build and test

Requires Xcode (Swift 6 toolchain) and macOS 14+.

```sh
export DEVELOPER_DIR=/Applications/Xcode.app/Contents/Developer  # adjust for your Xcode
cd gui
swift build
swift test                 # fake-CLI tests, no real xq needed
scripts/build-app.sh       # gui/build/XcodeQueue.app, ad-hoc signed, with xq packaged inside
```

`build-app.sh` also builds the Go `cmd/xq` (Go 1.26+) and packages it at
`Contents/Helpers/xq`, signing it with the app. `XQ_BIN=/path/to/xq` packages a
prebuilt binary instead, `CODESIGN_IDENTITY` signs with a real identity (hardened
runtime) and `BUNDLE_ID` sets a throwaway bundle identifier for tests.

Use `xq --version` in a new terminal to compare the installed CLI with
**About XcodeQueue**. A build from a source archive without revision
metadata reports `dev`. See [packaging and signing](../docs/work-items/39-packaging.md).

Live smoke with the real `xq` and a temporary repository, driven through macOS
Accessibility (needs Accessibility permission for the terminal). It checks that
Pause and Resume use the displayed queue and keep its active build running.
It also checks that Keep Running sends no cancellation, the log opens at its
latest lines and keeps scrollback, and confirming Cancel Job runs
`xq cancel` and ends the job as `cancelled`. It copies a job reference
and a diagnostic report to a private test pasteboard and checks that
opening the preview alone leaves it unchanged.

```sh
scripts/smoke-cancel.sh    # XQ_BIN / GUI_BIN override the built binaries
```

### Refresh the README screenshots

From the repository root, build the release app and capture the five
sample views in both macOS appearances.

```sh
gui/scripts/build-app.sh release
gui/scripts/capture-readme.py
```

Use a Mac with full Xcode, Python 3.9 or later and a graphical session.
The terminal needs Accessibility and Screen Recording access. The script
runs a copy of the app with a disposable home and example Atlas queue
data. It uses window-only captures, and leaves setup unconfirmed. Review
the PNGs under `gui/build/readme` before copying them into `docs/images`.
Check the selected row, the first Find match and the setup path in both
appearances. Update the alt text if the sample changes.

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

Updating the app leaves a running queue worker on its previous code. The
Resume button uses ordinary `xq resume`. To pass waiting jobs to the new
worker, follow [Resume after updating xq](../README.md#resume-after-updating-xq)
with the updated app's `Contents/Helpers/xq` in Terminal.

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

## Setup

Setup opens on first launch and can be reopened from the queue's More menu or
the empty state when a repository or its builder has yet to be set up. It has two pages, **Choose**
and **Review**. Move between them with Back/Continue, the page dots or a horizontal
two-finger swipe in either direction. A swipe that starts over an editable field or
sideways-scrolling output is left to that control.

On **Choose**, select the repository or task worktree and any agent integrations.
**My account** is the default. One installation works in every checkout on this
account, including worktrees created later. **This worktree** adds files only to
the selected checkout. **Use xq in Terminal** is independent of account setup.

If the queue shows **Worktree integration found**, choose **Review…** to
open setup without preselecting any installations. Under **My account**,
choose **Move to account** for each integration you want to move. Choose
**Remove project copy** when the account files already match. **Not Now**
dismisses the suggestion. Open **More → Set Up Queue and Agents…** to revisit it.

**Review** lists the project files, any shared settings entry, and the account
destinations. **Set Up** saves a private backup, verifies the account installation
and removes only the approved project copy. The result shows the backup path.
Restart the client and complete its trust steps. A customized integration needs
manual review. See [migration and recovery](../docs/validation/agent-routing.md#move-a-project-integration).

**Advanced** offers a custom `xq` and the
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

On **Review**, check the queue, selected agents, installation scope and Terminal
changes. Expand **Integration files** to see account paths. Setup reads the queue
with `xq status --json`. Only **Set Up** applies changes. Each chosen client
gets a separate `xq install <client> --global` or `xq install <client>` call.
An approved move adds `--migrate-worktree TOKEN` to the account install. Opening,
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
  An early exit, an empty reply or a timeout leaves PATH unverified.
  **Retry PATH Check** only verifies the reviewed installation. If the
  command or a managed startup block disappeared, review the repair first.
  Opening Settings or viewing a setup preview runs no shell.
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

Worktree-local hooks need `xq` on PATH. The account integrations use their own
copy at `~/.local/share/xcodequeue/agents/xq`, even if the app moves or the
Terminal copy disappears.

### Detection and worktree scope

- Claude Code, Codex CLI and OpenCode are detected by file presence in PATH
  (absolute entries only) and conventional home, Homebrew and `/usr` locations.
  Detection never runs the agent executables. Setup asks the selected `xq` for
  a read-only comparison with `xq agents --json` and adds `--worktree` for
  detected project files or hook settings. **Installed** means the
  files match. The client decides whether to trust and load them.
- Detected clients are suggested when they need installation. Clients already
  configured in the other scope stay unchecked. A second installation can
  cause two hooks to run. Only an explicitly selected move removes a
  project integration. Changing the folder, CLI or scope clears approval.
- An agent checks `xq -C DIR route --json` for its actual build directory.
  Switching projects in the app leaves that decision unchanged. See
  [agent routing and verification](../docs/validation/agent-routing.md).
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
and only the chosen account integrations. It checks routing from two linked
checkouts and an unrelated directory, a separate worktree-only installation,
and that new zsh
shells (login, login interactive, interactive, plain) resolve the installed `xq`
even though `path_helper` and a Homebrew-style `.zprofile` line put a disposable
prefix with an older `xq` first, that repeating setup changes nothing, that
deleting the Terminal copy leaves the GUI working until the explicit restore, that
a stale saved path and a conventional path saved by an earlier version both give
way to the bundled copy and that the installed copy works with the app deleted. It
also verifies the real home folder was not touched.

## Job titles, references and history

- With a [job title](../README.md#name-a-job), the first line shows up to four
  words and the second shows the Git branch. Hover over the title to read it
  in full. Without a title, the branch leads, followed by a compact command
  such as `xcodebuild test Team App` or `bazel test //app:tests`. Detached jobs
  show **Detached HEAD**. The optional description appears above the log.
- History is newest first by admission. **Branches** lists up to eight recent
  branches. A branch filter keeps all active builders visible. Grouping
  affects only history and is remembered across launches. The most recent
  group comes first. Each header shows the Git branch name, and the rows
  can show the command alongside the job title.
- The active job opens when there is no selection. Selecting a job requests its
  log without waiting for the next poll. It stays open across refreshes and
  phase changes while it remains in the queue.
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
  branch, commit and source path. When present, it also shows the working
  directory, snapshot input and isolation flag. **Copy for Agent** includes
  the job reference and source context, omitting raw arguments, logs,
  diagnostics, request IDs and user-supplied labels. Review the local paths before sharing it.
  Copying sends nothing outside your Mac.
- The sidebar shows the short commit when space permits. Completed jobs
  keep their outcome, exit code, diagnostics and captured output.

## Behavior notes

- The queue polls automatically. Use **View > Refresh Queue** or Command-R
  for an immediate read.
- "Safe to edit" appears only when `ready_to_edit` is true. Stopping, restoring,
  a blocked builder and "paused but not yet verified" are shown separately.
  Commands withdraw clearance until the app has a fresh response, including
  after switching between linked worktrees. A disconnected queue keeps
  its last snapshot for context and cannot grant clearance.
- Output age is informational. The output pane shows when 60 seconds pass
  without a new line from a running job.
- **Pause** and **Resume** apply to the queue shown when you click. The app
  rechecks the Git root and common directory. The bundled xq also verifies the
  [queue token](../docs/work-items/52-dispatch-controls.md) as it changes
  dispatch. If the project changed, refresh and check the title before retrying.
  You can switch projects as soon as the command finishes, while the app
  reloads the queue.
- Cancelling a waiting job with the bundled CLI uses `--if-queued` and the
  job's `control_token`. If it has started in the meantime, the app refreshes
  and lets you decide whether to stop it. A CLI without this support requires
  explicit confirmation and may still start the job before the command runs.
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
  confirmation of that preview. The CLI checks the preview token again under
  a maintenance lease. If the plan changed, preview it again. A client
  without preview tokens can show the inventory but cannot apply it
  through this app.

## CLI compatibility

The [shared CLI contract](../docs/work-items/contract.md) defines status,
logs, controls and cleanup reports. The app asks the CLI for every queue
read and mutation. It never writes queue state or reads worker log files
directly. The app resolves the selected folder to its Git worktree root for
queue controls. `--repo` is an app launch option.

Use [the full check script](../scripts/check.sh) to build the app's tests with
the current CLI, a numbered-reference CLI from before guarded cancellation
and a legacy CLI with opaque IDs. When running `swift test` manually, those
three optional paths are `XQ_BIN`, `XQ_PRE_GUARD_BIN` and `XQ_OLD_BIN`.

To reproduce a GUI test failure, run `./scripts/check.sh --swift-only`
from the repository root. This prints the toolchain versions, rebuilds
the same CLI binaries and runs the same Swift tests with fresh build
products. It skips the Go and adapter suites. For a useful report, include
the toolchain versions and the first failing test name and assertion.
Review the output for local paths and project details before sharing it.

`gui/Tests/XQCoreTests/Fixtures` are copies of `testdata/contracts`; a test fails if
they drift.
