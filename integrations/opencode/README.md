# OpenCode adapter

## Install once for this account

Run `xq install --global opencode`. The installer writes a [user plugin](https://opencode.ai/docs/plugins/)
at `~/.config/opencode/plugins/xcodequeue.js` and a [skill](https://opencode.ai/docs/skills/)
at `~/.config/opencode/skills/xcodequeue/SKILL.md`. It honors `OPENCODE_CONFIG_DIR`,
then `XDG_CONFIG_HOME/opencode`. Review the plugin and restart OpenCode.

The account plugin runs `~/.local/share/xcodequeue/agents/xq` directly, so
project settings, `XQ_BIN` and the Terminal installation do not select the
classifier. Both scopes use the same event adaptation and [routing rules](../../docs/validation/agent-routing.md).

If a worktree already has an XcodeQueue plugin, use **My account → Move to
account** in the updated app or [review that checkout from Terminal](../../docs/validation/agent-routing.md#move-a-project-integration).
Plain account installation leaves the old plugin in place. Restart OpenCode
after a move so it stops running the old hook.

## Optional worktree-local installation

`xcodequeue.js` installs to `.opencode/plugins/xcodequeue.js` (see
`manifest.json`, install manifest version 1). It sends each shell tool call to
`xq hook classify` (XQ-07 protocol version 1: `{schema_version, command, cwd}`)
and throws the classifier's `message` for a `block` decision, so OpenCode
refuses the call with the `xq run` hint. The command rules stay in the
classifier. The binary is `xq` from PATH, or `$XQ_BIN`.

## Event adaptation

| | V1 (`plugin`) | V2 (`plugins`) |
| --- | --- | --- |
| Entry | default export `server(ctx)` | default export `id` + `setup(ctx)` |
| Hook | `"tool.execute.before"(input, output)` | `ctx.tool.hook("execute.before", event)` |
| Tool | `input.tool === "bash"` | `event.tool === "shell"` |
| Command / workdir | `output.args.command` / `.workdir` | `event.input.command` / `.workdir` |
| Session directory | `ctx.directory` | `ctx.location.directory` |

The classifier cwd is `path.resolve(session directory, workdir)`. A plugin
loaded in a linked task worktree uses that worktree as the session directory.
Empty commands and non-shell tools are ignored. A relative or missing session
directory produces a hook error. A `pass` diagnostic is logged via
`client.app.log` when available. A classifier `block` always stops the call.

### If the classifier is unavailable

When the executable is missing, times out or returns an invalid response,
the plugin lets common literal commands such as `ls`, `cat`, `rg`,
`git status`, `git diff` and `command -v xq` reach OpenCode's usual permission
checks. Each command in a simple list or pipeline must qualify. It logs one
warning per outage when a logger is available. After a timeout, qualifying
commands skip the classifier for 30 seconds.

Builds, scripts, unknown tools and complex shell expressions still require a
verdict. The hook retries the classifier for these calls and reports how to
repair the installation if it fails. For an account installation, reinstall
OpenCode's integration from the updated app and restart OpenCode. For a
project installation, check the OpenCode process's PATH or `XQ_BIN`, or move
the integration to the account. Updating the app alone leaves old plugins
unchanged.

## Worktree setup and existing configuration

Both API generations auto-discover `.js` files in `.opencode/plugins/`, so the
manifest has no `config_edits`: the user's `opencode.json(c)` `plugin` or
`plugins` arrays are never touched. (V1 `plugin` accepts npm packages only and
V2 skips a single-file path, so a config entry would not work.) The skill goes
to `.opencode/skills/xcodequeue/SKILL.md`, the documented canonical location.
The trust step tells the user to review the plugin and restart OpenCode.

## Compatibility (verified against official docs, 2026-12-11)

- V1 docs (`opencode.ai/v1/docs/plugins`): `tool.execute.before` receives
  `input.tool` and mutable `output.args`; throwing blocks the call; `bash` has
  `command`. The object `server()` export form is supported in OpenCode
  `1.18.29`; older V1 releases expect function exports, so **target 1.18.29 or
  later V1**.
- V2 docs (`opencode.ai/docs/build/plugins/server`, `migrate-v1`,
  `tools`): `Plugin.define({id, setup})`, `ctx.tool.hook("execute.before")`,
  `ctx.location.directory`; the `shell` tool has `command` and `workdir`.
  The plugin uses a plain `{id, setup}` object rather than importing
  `@opencode/plugin`. The docs state V2 reads `id` and `setup()` from the
  default export, but do not publish an exact V2 release number.
- Not verified from docs: that throwing in a V2 `execute.before` hook blocks
  the call (the migration guide's V2 example throws), the full
  `ToolExecuteBefore` field list (only `tool` and `input` are used), and
  whether subagent sessions pass through the hook (a V1 issue reports they do
  not; the tool hook is therefore a complement to the skill and instructions).

## Tests

`node --test integrations/opencode/xcodequeue.test.mjs` (also run by
`go test ./integrations/opencode`, which skips it without Node). OpenCode was
not on PATH, so tests drive synthetic V1 and V2 events through the adapter
against `testdata/fake-xq.mjs`, a stand-in for the classifier, in a real linked
`git worktree`. They cover block, pass, linked worktree cwd, `workdir`
override, protocol errors and coexistence with an existing plugin config.

## Pending live validation (XQ-19)

On the target Mac with real OpenCode and the XQ-17 `xq`: confirm on both the
installed V1/V2 release (`opencode --version`) that the plugin loads from
`.opencode/plugins/`; that a blocked `xcodebuild` shows the hint; that V2 blocks
on throw and supplies `event.tool`/`event.input` as assumed; that `workdir` is
relative to the session directory; subagent coverage; and that the diagnostic
log appears.
