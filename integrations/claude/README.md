# Claude Code adapter

## Install once for this account

Run `xq install --global claude`. XcodeQueue puts the [personal skill](https://code.claude.com/docs/en/skills)
in `~/.claude/skills/xcodequeue/SKILL.md` and adds a [Bash `PreToolUse` hook](https://code.claude.com/docs/en/hooks)
to `~/.claude/settings.json`. A custom `CLAUDE_CONFIG_DIR` replaces `~/.claude`.
Restart Claude Code and check `/hooks` and workspace trust.

The account hook runs `"$HOME/.local/share/xcodequeue/agents/xq" hook pre-tool-use`
directly. It needs Git but no shell adapter, `jq`, `plutil` or Terminal copy
of `xq`. It uses the event directory and the same classifier as the project
adapter. An unrelated project keeps its normal permission flow. A failure
to determine the repository requests a denial with a diagnostic.
See [account routing and verification](../../docs/validation/agent-routing.md).

## Optional worktree-local installation

A repo-local `PreToolUse` hook for Claude Code's `Bash` tool. It forwards the
command and Claude's current `cwd` to `xq hook classify` (version 1 protocol in
[internal/classifier/README.md](../../internal/classifier/README.md)) and
returns Claude's documented response.

| File | Purpose |
| --- | --- |
| `pre-command.sh` | POSIX `sh` hook. Needs `jq` or macOS `plutil`, and `xq` on `PATH`. |
| `manifest.json` | Version 1 install manifest ([XQ-01](../../testdata/contracts/README.md)) consumed by the installer. |
| `adapter_test.go`, `testdata/` | Synthetic event tests, including a classifier-backed stand-in for `xq`. |

### Worktree script behavior

- Event: `PreToolUse`, matcher `Bash`. The script reads `tool_name`,
  `tool_input.command` and `cwd`. `cwd` is Claude's current directory, so it
  follows `cd` and entered worktrees. Other tools and empty commands pass.
- `block` returns exit 0 with
  `{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"…"}}`.
  The reason is the classifier message (the `xq run` hint) and any coverage
  diagnostic. Claude sees the reason and can resubmit through `xq run`.
- `pass` prints nothing and exits 0, so Claude's normal permission flow
  applies. The hook never returns `allow`. A pass with a coverage diagnostic
  prints `{"systemMessage":"XcodeQueue coverage (code): …"}` for the user.
- An invocation or protocol failure (missing `xq`, bad JSON, relative cwd,
  unsupported version) exits 1 with a stderr message. Claude Code treats other
  exit codes as non-blocking and shows the error. The manifest deliberately does
  not set `onFailure: "block"`, since that would block every shell command when
  `xq` is absent. Teams that want fail-closed can add `"onFailure": "block"`
  (Claude Code 2.1.295 or later).
- The script only parses text and calls `xq hook classify`. It never executes or
  rewrites the submitted command.

### Worktree setup

`xq install claude` applies `manifest.json`: copies the shared skill to
`.claude/skills/xcodequeue/SKILL.md`, the hook to
`.claude/hooks/xcodequeue-pre-command.sh` (executable), and appends the hook
entry under `hooks.PreToolUse` in `.claude/settings.json`. Claude Code then
asks the user to trust the project hooks. `xq init` must have registered the
repository, otherwise every command passes. Set `XQ_BIN` to use a non-`PATH`
`xq`.

## Coverage

Claude Code 2.1.330 documents `PreToolUse` input for `Bash` with `command`,
`description`, `timeout` and `run_in_background`; the hook sees foreground and
background Bash calls alike. Classification coverage is the XQ-07 list.
Not covered by this hook:

- The `PowerShell`, `Monitor` and MCP tools, and any shell command that does
  not pass through the `Bash` tool.
- Commands in other processes the model launches indirectly (scripts it writes
  and runs). The classifier reports `unsupported_shell_syntax` or
  `unsupported_wrapper` for nested shells it can see.
- Subagent Bash calls are expected to reach the project hook; unverified live.
- Skill and repo instructions remain complementary.

## Version and validation

- Hook schema read from the current official docs (see sources) and checked
  against the locally installed Claude Code 2.1.330. Minimum tested version:
  2.1.330. `onFailure` needs 2.1.295 and is not used. Nothing newer than
  2.1.330 is assumed.
- Tested here with synthetic events only (`go test ./integrations/claude`),
  against both the `jq` and `plutil` paths.
- Left for [XQ-19](../../docs/work-items/19-target-mac.md): a live Claude Code
  session on the target Mac confirming the trust prompt, a denied
  `xcodebuild test` reaching the model with the `xq run` hint, `cwd` after `cd`
  and in a linked worktree, and that a missing `xq` shows a non-blocking error.

## Sources

- Hooks reference: <https://code.claude.com/docs/en/hooks> (Hook input and
  output, PreToolUse input and decision control, exit codes, `onFailure`,
  `${CLAUDE_PROJECT_DIR}`), fetched 2026-12-11.
