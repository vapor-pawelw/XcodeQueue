# Classifier and hook contract

The Go package is `xcodequeue/internal/classifier` in the XQ-01 module.
`Classify(ctx, request, resolve)` accepts shell text and an absolute cwd. It
consults the supplied `Resolver` for directories that could contain a match
or need a coverage diagnostic. A resolver returns nil rules for an unrelated
directory. `RepositoryResolver(repo ports.Repository)` uses the XQ-02 Git
common directory and builder registration to recognize all registered
worktrees, including linked task worktrees.

## Account hooks and routing

The [account skill](../../integrations/shared/account-SKILL.md) asks
`xq -C DIR route --json` which repository owns a build. `ResolveRoute`
also serves every adapter. It checks the registration in the state directory
for the canonical Git common directory. A missing builder, pause or failed
job cannot turn an existing registration into `direct`. A missing registration
beside durable state or an unreadable registration is an error.

Account Codex and Claude hooks call `xq hook pre-tool-use` with one JSON
event on stdin. The adapter passes the Bash event's `cwd` and
`tool_input.command` to `Classify`. A normal pass is silent. Diagnostics
use `systemMessage`. Blocks and lookup errors use
`hookSpecificOutput.permissionDecision` set to `deny`. Extra client fields
are accepted. The adapter never grants permission. OpenCode uses the same
classification through the versioned JSON protocol below.

## Classifier CLI protocol

XQ-17 wires `xq hook classify` to
`classifier.RunHook(ctx, stdin, stdout, classifier.RepositoryResolver(repo))`.
The adapters send one JSON object on stdin and close stdin. Use the shell event's
effective cwd, including any client-specific working-directory override.

```json
{"schema_version":1,"command":"xcodebuild -scheme 'Demo App' test","cwd":"/repo/task"}
```

A successful invocation exits zero and writes one newline-terminated JSON object
on stdout. Both decisions use this exit status. A block includes the first
recognized invocation and a human-readable `message`. `match.tool` is the
tool basename or configured repository-relative script path. `match.cwd` is
the effective command directory and `match.action` is one of `build`, `test`,
`generate`, or `launch`.

```json
{"schema_version":1,"decision":"block","match":{"tool":"xcodebuild","action":"test","cwd":"/repo/task"},"message":"Use XcodeQueue for this test command. The source directory is \"/repo/task\". Submit the same argv there or pass `-C DIR` before the xq subcommand. For local HEAD only, use `xq run -- PROGRAM ARG...`. For current edits to indexed files, use `xq run --snapshot -- PROGRAM ARG...` from a task checkout separate from all builders. With `--snapshot`, add `--include PATH` before `--` for each reviewed untracked file. Use a literal path relative to the worktree root."}
```

```json
{"schema_version":1,"decision":"pass"}
```

Relay the full block message as a single line. Both source choices appear
on every block. The classifier does not check for edits or select a source.
The [source guidance](../../docs/work-items/51-agent-guidance.md) explains
when to use each form of `xq run`.

An optional `diagnostic` has `code` and `message`. Coverage codes are
`unsupported_shell_syntax`, `unsupported_wrapper`, and
`unknown_working_directory`. A pass can carry a diagnostic if the hook could
not inspect part or all of an in-scope command. A block can carry a diagnostic
from an earlier part of the command. Use `decision` to select the client
response, relay `message` for a block, and surface diagnostics through the
client's available diagnostics channel.

Malformed JSON, unsupported versions, a missing or relative cwd, and
repository or config errors return an error. XQ-17 writes the error to stderr
and exits nonzero. The [OpenCode adapter](../../integrations/opencode/README.md#if-the-classifier-is-unavailable)
can still pass a limited set of ordinary commands to the client's permission
checks while it reports a classifier outage. An empty command is a pass.
The hook contract has no raw argv
or command echo in its output.

## Repository script rules

For a registered worktree, `RepositoryResolver` reads the optional
`.xcodequeue/classifier.json` in that worktree root. Version 1 accepts a
`scripts` mapping from clean slash-separated repository-relative paths to
actions.

```json
{"schema_version":1,"scripts":{"scripts/generate-project":"generate","scripts/launch-app":"launch"}}
```

For example, from the worktree root, `./scripts/generate-project` matches
the first rule. The same script can be invoked via an absolute path, from a
subdirectory through a relative path, or as the literal file operand of
`sh`, `bash`, or another supported shell. Bare command names use the built-in
tool rules. Path-based script matching uses the resolved worktree and lexical
script paths. The actual target repository supplies its script names and actions.

## Coverage

- Direct commands, quoted words, literal executable paths, common `env`,
  `command` and `xcrun` prefixes and shell assignments.
- Simple lists, `&&`, `||`, pipelines, line continuations and ordinary
  file redirects. Each pipeline stage uses the incoming cwd. The hook checks
  syntactically present commands even when a branch might be skipped.
- A literal `cd DIR && …` changes the cwd on the success branch. The
  classifier tracks the prior cwd on the failure branch. At a join where the
  cwd depends on an earlier command result, affected invocations receive a
  coverage diagnostic. Shell options, `CDPATH` and shell aliases are outside
  the modeled cwd behavior.
- `xcodebuild` recognizes default and explicit builds, testing, package
  resolution and common project-output actions. Help, versions, list and
  inspection flags pass. Bazel recognizes `build`, `test`, `coverage`,
  `run` and `mobile-install`. Steve recognizes `build`, `test`,
  `generate`, `run` and `launch`. Typical help, version and read-only
  subcommands pass. Direct `xq` commands pass.
- Shell command strings such as `bash -lc '…'`, eval, sourcing, shell
  expansions that affect the command or its action, grouping, background
  jobs, here-documents and other unsupported shell grammar receive coverage
  diagnostics when the classifier can establish registered scope. Expansion
  in an ordinary argument does not hide a known literal action.
- The classifier parses submitted text and reads repository metadata and
  rules. It never executes, mutates, or rewrites the submitted text.
