# Installing integrations

## Account scope

`xq install --global <claude|codex|opencode|all>` calls `Installer.InstallGlobal`
without discovering a repository. Each client gets the embedded
`integrations/shared/account-SKILL.md` and a user hook or plugin. The
installer merges the JSON settings for Bash integrations and binds the
OpenCode adapter to the same executable at `~/.local/share/xcodequeue/agents/xq`.
User directories come from the selected client configuration and must
resolve under the home folder. Existing links and custom files become
conflicts. See [paths, upgrades and removal](../../docs/validation/agent-routing.md).

The shared helper is a copy of the running executable. Only unmodified files
recorded in `~/.local/share/xcodequeue/agents/installed.json` can be replaced
during an update. This receipt tracks individual assets by SHA-256. Client
configuration documents remain under user control. An installation can succeed
for one client and report a conflict for another. Report paths start with `~/`.

`xq agents --json` calls `InspectGlobal`. It uses the installation plan and
merge checks in preview mode. No files are created or replaced, and no agent
or hook runs. The result describes file state separately from client trust.

### Moving a project integration

`xq agents --worktree --json` also calls `InspectWorktree`. It reports the
selected worktree root and, where applicable, each client's relative paths,
hook settings file and preview token. Unknown file contents, duplicate or
modified hook groups, unsafe paths and account conflicts require manual
review. Earlier project installations have no receipt, so the inspector
recognizes only current embedded content and known historical file digests.

`xq install --global CLIENT --migrate-worktree TOKEN` calls `MigrateWorktree`
for a single client. It locks the account before the checkout, checks the
reviewed plan and preflights the account install. It archives the project
assets and the matching JSON group under a private backup directory, then
installs and verifies the account files. Only then does it remove the local
hook group and project files. Each write is independent. A partial failure
reports completed operations and the backup path when available.
See [migration and recovery](../../docs/validation/agent-routing.md#move-a-project-integration).

## Worktree scope

Use one selector with `xq install <claude|codex|opencode|all>`.
The CLI handles help and argument count, resolves the
current Git **worktree root** from the caller's directory, and passes that root
and selector to `install.Installer.Install`. Use the source worktree root even
when a separate builder is registered. Installation works before `xq init`.
Explicit target selection follows the [Crit quick-install model](https://github.com/tomasz-tomczyk/crit/blob/main/integrations/README.md#quick-install).

### Embed the inputs

Pass the adapter manifests as a slice of `model.InstallManifest`. The built
command supplies all three. One target only needs its own manifest. The installer
validates selected manifests, their sources, paths and config values before
writing installation files.

`Installer.Assets` is an `fs.FS` using repository-relative asset keys, including
`integrations/shared/SKILL.md`, `integrations/shared/repository-instructions.md`
and each manifest's `files[].source`. An embed in the `integrations` package
has package-relative keys. Its adapter to the installer FS should strip the
leading `integrations/` before opening an asset. All reads come from this FS.

The skill is copied byte for byte to each selected `skill_destination`. Matching
shared destinations are installed and reported once. The shared repository
instruction snippet is returned as `Report.RepositoryInstructions`. Present it
as a template the user can add to their existing instructions if desired. The
manifest contract declares no instruction-file destination, so installation
leaves repository instruction files untouched.

### Handle the report

- Print `Changed` and `Unchanged` as worktree-relative paths. A repeat with the
  same inputs and files reports zero changes. An existing asset with different
  bytes or execute permissions is a conflict.
- Print each `Conflict` with its `Path`, `Reason` and `Resolution`. Return an
  unsuccessful status if any conflict was reported. A conflict preserves the
  original file and allows work on independent paths. A selected client's
  config is skipped if an asset that client requires has a conflict.
- Print each `TrustStep` with its client and instructions. The client handles
  its own trust or approval. When there are conflicts, tell the user to resolve
  them before following any trust steps.
- An error indicates invalid inputs or an operational failure. Show any partial
  report alongside the error. Writes are atomic per file, and rerunning can
  finish after a partial installation.

Destinations must use clean repository-relative slash paths. A symlink or
incompatible filesystem entry in a destination path is reported as a conflict.
The installer uses a worktree-scoped lock to serialize concurrent installations.

## Config formats

| Format | Handling |
| --- | --- |
| `json` | Strict JSON object. Preserve the existing text and insert only missing entries, with the needed separators. |
| `jsonc` | JSON object with line comments, block comments and trailing commas. Preserve existing settings and comment text. |
| `toml` | Provide `Installer.TOML` when a selected manifest uses TOML. For example, set it to `&install.TOMLCodec{Unmarshal: toml.Unmarshal, Marshal: toml.Marshal}` from [go-toml/v2](https://pkg.go.dev/github.com/pelletier/go-toml/v2). The codec must decode tables into `map[string]any`, arrays into `[]any`, and preserve native TOML scalar types. An applied edit re-encodes the document, which may change formatting and drop comments. A no-op keeps the original bytes. |

Edits adhere to the [foundation manifest contract](../../testdata/contracts/README.md).
`set` adds a missing key. `append` adds an item to an array or creates the array.
An equal value is already installed. An append match path can identify a
customized entry with the same identity. Malformed files, incompatible value
types, and customized entries leave the entire config file intact. Each
manifest must specify the correct file for the supported client, including its
JSON or JSONC variant. XQ-17 must supply the TOML dependency centrally if a
production manifest declares that format.

The installer tests use the foundation Claude fixture and synthetic Codex and
OpenCode manifests. XQ-17 should check the actual embedded assets and manifest
paths together. XQ-18 covers the binary rerun and hook smoke test. XQ-19 covers
client discovery, trust and live hooks on the target Mac.
