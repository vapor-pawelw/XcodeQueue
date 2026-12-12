# Codex CLI adapter

## Install once for this account

Run `xq install --global codex`. The [user skill](https://learn.chatgpt.com/docs/build-skills#where-codex-loads-local-skills)
goes in `~/.agents/skills/xcodequeue/SKILL.md`. The installer adds a Bash
`PreToolUse` group to `$CODEX_HOME/hooks.json` (normally `~/.codex/hooks.json`).
Its command runs `"$HOME/.local/share/xcodequeue/agents/xq" hook pre-tool-use`
directly. The hook needs Git and works without project scripts, Python or a
Terminal copy of `xq`. Restart Codex and use [`/hooks`](https://learn.chatgpt.com/docs/hooks#where-codex-looks-for-hooks)
to review and trust the user hook. Check any existing project registrations
before enabling both scopes.

The [routing check](../../docs/validation/agent-routing.md) uses the directory
in the event. An unrelated repository gets a silent pass. A recognized build
in a registered repository gets a denial and a resubmission hint. An error
resolving the repository also requests a denial, with a diagnostic.

## Local shell events

The adapter targets local macOS Codex CLI. The local binary reported
`codex-cli 0.171.0`. That version exposes local shell calls, including
`exec_command`, as `PreToolUse` events with the canonical tool name `Bash`.
The original shell text is in `tool_input.command`. For local execution,
Codex resolves the tool's working directory (including `workdir`) before
sending it in the event's top-level `cwd`. The hook process starts in the
session directory. Only the worktree-local launcher looks up its script
through that directory's Git root.
[Hooks guide](https://learn.chatgpt.com/docs/hooks#pretooluse) ·
[0.171.0 exec handler](https://github.com/openai/codex/blob/rust-v0.171.0/codex-rs/core/src/tools/handlers/unified_exec/exec_command.rs#L331-L365) ·
[0.171.0 event serialization](https://github.com/openai/codex/blob/rust-v0.171.0/codex-rs/hooks/src/events/pre_tool_use.rs#L102-L116)

The adapter uses the [version 1 classifier protocol](../../internal/classifier/README.md).
A block returns `hookSpecificOutput.permissionDecision: "deny"` with the
classifier's `xq run` hint. An ordinary pass exits silently. Coverage
diagnostics surface as Codex `systemMessage` warnings. An invalid event or
classifier failure reports a hook error on stderr with exit status 1. Codex
can continue the tool call on a hook error or timeout.
[Hooks guide](https://learn.chatgpt.com/docs/hooks#pretooluse)

Coverage follows the shared classifier's shell grammar and supported commands.
The adapter covers a local command when it starts. Interactive `write_stdin`,
remote execution, non-shell tools, and execution outside Codex are outside
the supported surface. In 0.171.0, a remote tool's event may carry the host
directory instead of the remote command's working directory.
[Tool coverage](https://learn.chatgpt.com/docs/hooks#tool-coverage) ·
[0.171.0 event serialization](https://github.com/openai/codex/blob/rust-v0.171.0/codex-rs/hooks/src/events/pre_tool_use.rs#L173-L196)

## Optional worktree-local installation

1. Make `git`, `python3`, and the integrated `xq` binary available on Codex's
   hook PATH. Run `xq install codex` from the checkout where Codex will start.
   The [version 1 manifest](manifest.json) installs the adapter at
   `.codex/hooks/xcodequeue-pre-command.py`, appends the `^Bash$` matcher group
   to `.codex/hooks.json`, and installs the shared skill at
   `.agents/skills/xcodequeue/SKILL.md`.
2. Ensure the files are present in each linked checkout where Codex will
   start, either by checking out the installed files or by installing there.
   Codex can discover the main checkout's hook configuration from a linked
   checkout. The launcher still resolves the script in the session checkout,
   even when the tool executes in another checkout.
3. Start Codex in the trusted project. Use `/hooks` to review and trust the
   XcodeQueue `PreToolUse` entry. Review it again when Codex marks a changed
   definition for review.

[Project hook discovery and trust](https://learn.chatgpt.com/docs/hooks#where-codex-looks-for-hooks) ·
[Project skills](https://learn.chatgpt.com/docs/build-skills#where-codex-loads-local-skills)

## Verification

Run `python3 integrations/codex/test_adapter.py` from the source checkout.
The synthetic events exercise the manifest's command in temporary Git worktrees
with a simulated `xq hook classify`. They check the wire request and response for
a build, a queued invocation, a routine command, and a linked worktree reached
both as the session checkout and through a tool working-directory override.
`go test ./internal/classifier` exercises the shared classifier independently.

For the [target Mac check](../../docs/work-items/19-target-mac.md), use a
registered disposable checkout with the integrated binary and the installed,
trusted hook. Ask Codex to issue `xcodebuild -scheme __xq_hook_probe__ build`
as a direct local shell tool call. Verify that Codex shows the hook's denial
and `xq run` hint before any build output. Ask it to issue `git status --short`
and verify that it runs. Repeat from a linked checkout subdirectory and with
a local tool working-directory override pointing into the linked checkout.
Live project discovery, trust, and command interception remain pending.
