# Account integrations and worktrees

An account install makes XcodeQueue available to agents on this Mac.
Each Git repository opts in separately. Register a project with **Set Up**
or `xq init` once. Linked worktrees of that repository, including those
created later, share the queue. An independent clone has a different Git
common directory and a separate registration.

## Check an existing setup

Run these commands from a Terminal where `xq` is available. Replace the
directories with the places the build would actually run.

```sh
xq agents
xq -C "/path/to/main" route --json
xq -C "/path/to/task/App" route --json
xq -C "/path/to/another/clone" route --json
```

Without a Terminal installation, use `"$HOME/.local/share/xcodequeue/agents/xq"`
in place of `xq` after account setup. For an update, use the newer executable
from the app or the command line.

| Check | Expected result |
| --- | --- |
| `xq agents` | `installed` for each selected client. The file check cannot confirm client trust. |
| Registered main checkout | `decision` is `queue`. |
| Linked task checkout | Same `repository_id` as main. `worktree` is the task root and `working_dir` is `App`. |
| Unregistered clone | Different `repository_id` and `decision` is `direct`. |
| Ordinary folder outside Git | `decision` is `direct`. Git-specific fields are absent. |
| Broken worktree link or unreadable registration | Nonzero exit. Diagnose the location before building. |

The `cwd` field gives the resolved directory. Use it with `-C` when submitting
and monitoring the job. The selected project in the desktop app has no bearing
on routing. A `queue` result does not promise immediate dispatch. A paused or
blocked queue still owns the project. A client timeout leaves an admitted job
alone. Check its reference before trying again.

## What the agent sees

The [account skill](../../integrations/shared/account-SKILL.md) asks for the
directory of the build, including a tool's working-directory override or a
preceding `cd`. For `direct` the agent keeps the original program, arguments
and normal permission checks. For `queue` it can submit from the same directory
using `xq -C DIR run -- PROGRAM …` or add `--snapshot` for working-file edits.
The builder runs the program in the matching subdirectory. Absolute paths in
program arguments stay absolute. Prefer project-relative inputs when the build
must read the builder's checkout.

The hook is a second check for [recognized commands](../../internal/classifier/README.md).
A local `xcodebuild test` in a registered checkout receives a denial with
the source directory and resubmission instructions. A direct command in an
unregistered checkout passes silently. No hook executes the command, creates
a job or grants permission. Client event coverage varies. An indirect script,
remote executor or tool that emits no shell event may need the skill or
explicit guidance.

## Files and trust

Use `xq install --global codex`, replacing `codex` with `claude`, `opencode`
or `all` as needed. The GUI's **My account** option runs each selected install
separately. The following table shows default paths relative to `$HOME`.

| Client | Skill | Hook or plugin |
| --- | --- | --- |
| [Codex CLI](../../integrations/codex/README.md) | `.agents/skills/xcodequeue/SKILL.md` | `.codex/hooks.json` |
| [Claude Code](../../integrations/claude/README.md) | `.claude/skills/xcodequeue/SKILL.md` | `.claude/settings.json` |
| [OpenCode](../../integrations/opencode/README.md) | `.config/opencode/skills/xcodequeue/SKILL.md` | `.config/opencode/plugins/xcodequeue.js` |

The installer honors `CODEX_HOME` for Codex hooks, `CLAUDE_CONFIG_DIR` for
Claude files, and `OPENCODE_CONFIG_DIR` or `XDG_CONFIG_HOME/opencode` for
OpenCode. Use absolute locations under your home folder. A symlink in an
installation path is reported as a conflict. An app launched from Finder may
lack variables exported in a shell. Use `xq agents --json` in the same
environment as your agent to inspect the actual paths.

1. Restart the client. Review the Codex or Claude Code entry in `/hooks` and
   complete any required trust step. For OpenCode, review the plugin before
   restarting. A client can discover a skill while its hook still awaits review.
2. Check for older project hooks with `xq agents --worktree`. Use one scope
   per client to avoid duplicate calls. **This worktree** keeps the
   project-specific installation and requires `xq` on the hook PATH.
3. After an upgrade, check `xq agents` with the new binary. `update` means
   some existing files need attention. Repeat the account install to update
   files that still match the install record. Investigate `conflict` or
   `unavailable` before retrying. Existing user edits are preserved.

## Move a project integration

Open the affected worktree in the updated app. Choose **Review…** or
**More → Set Up Queue and Agents…**, then **My account**. Select **Move to account** for the
affected client, or **Remove project copy** if the account files already
match. Click **Continue** to review each path, then **Set Up** to apply.
The Terminal switch is independent of this move.

Alternatively, in Terminal, change to that worktree and run the updated
helper directly if the shell cannot find `xq`. Adjust the app path if needed.

```sh
XQ="/Applications/XcodeQueue.app/Contents/Helpers/xq"
"$XQ" agents --worktree
```

Read the preview and replace `TOKEN` with the value shown for OpenCode.
For Claude Code or Codex, use the corresponding client and its own token.

```sh
"$XQ" install --global opencode --migrate-worktree TOKEN
"$XQ" agents --worktree
```

The preview works before queue registration. It never runs a client or hook.
The move affects only the reviewed checkout. A token expires if a project
file changes. **Remove project copy** requires the account integration to
remain installed. If it disappears, review a new plan before reinstalling.
A customized file, symlink, conflicting account installation
or ambiguous hook needs manual review. A normal `install --global` never
removes a project hook.

The installer first saves a private backup under
`~/.local/share/xcodequeue/agents/backups/`. It verifies the account files
before removing the local plugin, skill or hook script. For shared JSON
settings it saves the matching hook group in `PreToolUse.json` and removes
only that group. Tracked file changes appear in Git. Other worktrees can
still contain project copies, so check those separately. A checkout that
restores a tracked plugin can bring the old hook back.

If a move stops partway through, rerun the preview and check the reported
backup directory. Each saved file keeps its worktree-relative path.
To restore a local integration, disable its account hook first, restore
the desired files and insert any saved group into `hooks.PreToolUse` only
if absent. Preserve the rest of the settings. Restart the client and
complete its trust steps. For OpenCode, verify `git status` and check
`xq -C DIR route --json` for the intended build directory.

## Disable or remove

First disable the relevant user hook in the client or remove only its
XcodeQueue entry from `hooks.PreToolUse` in the JSON file above. The command
is `"$HOME/.local/share/xcodequeue/agents/xq" hook pre-tool-use`. Preserve all
other hooks and settings. For OpenCode, move only `plugins/xcodequeue.js` out
of the plugin directory. Check for a separate project installation if the
hook still runs.

Remove the selected user skill file if you no longer want that guidance.
Other clients may also read shared skill locations. Once no remaining agent
uses the shared helper, the files `xq` and `installed.json` in
`~/.local/share/xcodequeue/agents/` can be removed. Leave the builders,
queue state, saved jobs and optional Terminal installation in place.

## Reproduce the checks in a disposable home

From the XcodeQueue source checkout, run the focused integration tests.

```sh
go test -count=1 ./tests/e2e -run '^(TestAccount|TestRoute|TestInstallerAndHooks)'
```

With Codex CLI on PATH, this optional check runs the local app-server's
`skills/list` and `hooks/list` against a temporary main checkout, a new linked
worktree and a separate clone. It uses a disposable home, starts no chat,
and grants no trust. Pass an absolute path to the executable you want to test.

```sh
python3 docs/validation/codex-discovery.py --xq ./gui/build/XcodeQueue.app/Contents/Helpers/xq
```

Codex CLI 0.177.1 discovered one user skill and one user hook in all three
locations on macOS 27.0. The hook reported `untrusted` in the new account.
The helper returned `queue`, `queue` and `direct` respectively. The CLI
integration tests separately replay Bash events through both installed hooks
and exercise the OpenCode plugin with Node. These checks cover file discovery
and routing. They leave live client approval and model behavior to the user.

In a separate control with only a worktree installation, the same Codex CLI
reported one project skill in the main checkout and none in the linked
checkout. With both scopes installed, Codex listed two skills in the main
checkout. The account skill remained available in the linked checkout.
