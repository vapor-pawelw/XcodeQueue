# Dedicated builder cleanup

Pause the queue and wait for every dedicated builder to be idle and verified.
Run `xq clean --json` and review each path, kind and estimated byte count.
To apply just that preview, pass its `preview_token` back in the same repository.

```sh
xq clean --apply --if-preview "$token" --json
```

An unguarded `xq clean --apply` still acts on the current inventory. Only an
explicit apply deletes outputs. Normal work, diagnostics and previews never
clean them. Keep job logs, worktrees, personal files and shared LFS/Bazel
caches outside the output namespace.

## Pool outputs

The pool worker registers a slot only when it creates that slot's directory
under `<state-dir>/cleanup-outputs/`. A queue-private `cleanup-slot-N.json`
record binds the repository and slot to the device and inode of both the
directory and its empty `.xq-cleanup-owner` file. Each slot publishes its own
record atomically. Concurrent jobs leave one another's records and the
custom inventory alone.

The complete registered slot directory is disposable, including all files
placed in `$XQ_SLOT_OUTPUT_DIR`. The worker may keep using an older or
manually created slot directory but never adopts it. A renamed replacement,
missing marker or copied marker cannot establish ownership on its own. If a
slot already existed before upgrading, inspect it before deliberately
registering it through the custom inventory. If XQ creates the slot again
after cleanup, it publishes a fresh record.

Automatic slot removal first makes a temporary hard link to the ownership
marker in the output parent. If this fails, the slot remains intact. If
the final directory removal fails, cleanup can restore that same marker
without overwriting a new file or claiming a replacement directory.

## Custom inventory

An output producer can explicitly register names in
`<state-dir>/cleanup-outputs.json`. Create each output below
`<state-dir>/cleanup-outputs/` and register its exact name and kind. Publish
updates by atomic replacement. Keep the inventory and output root private
to the queue. Explicit entries retain their original semantics and take
precedence over automatic registration of the same slot.

```json
{
  "schema_version": 1,
  "outputs": [
    {"name": "DerivedData", "kind": "derived_data"},
    {"name": "build-results", "kind": "output_directory"},
    {"name": "summary", "kind": "artifact"}
  ]
}
```

Names are exact, single path components made of ASCII letters, digits,
underscores and hyphens, starting with a letter or digit. The `artifact` kind
accepts a regular file or directory. The other kinds require directories. A
missing inventory contributes no custom entries. Missing outputs are skipped.
Keep entries for outputs a producer can regenerate after cleanup.
The scope excludes any paths inferred from
argv, Git ignores, standard tool cache locations, or directory names alone.

## Preview and deletion

Preview reads the inventory and reports logical bytes in regular files.
Apply takes a maintenance lease, acquires the checkout locks for all slots,
rebuilds the plan and verifies candidates before deletion. A single builder
uses the primary checkout lock when present. Preview never takes these
locks. Top-level symlinks are refused. Descendant symlinks inside
owned directories are removed as links and their targets are preserved.
The scan refuses nested Git metadata and filesystem device crossings.
For example, a Swift package checkout with a `.git` file or directory
blocks the entire preview and guarded apply, even for other slots.
Keep package checkouts outside registered outputs. Direct apply reports
the protected path as a failure and may still remove other eligible paths.
With `--if-preview`, a mismatch or failed inspection refuses the entire plan
before deletion. Obtain a fresh preview and review it again. The token
fingerprints the physical worktrees, Git directories, checkout locks,
queue state directory, inventory, output identities and tree metadata.
It does not hash file contents, and it cannot freeze external writers.
Keep output producers coordinated through queue ownership during apply.
See [XQ-35](../../docs/work-items/35-guarded-cleanup.md) for the token limits.

## XQ-17 integration

Discover the caller's repository, verify the existing registration through
XQ-02, and bind XQ-03's store to that repository's state directory. Dispatch
the arguments following `clean` to
`cleanup.Run(ctx, args, registration, queueStore, process.LookupIdentity, verifyPoolSlot, stdout, stderr)`
and propagate its exit status. Use the process supervisor's real
`LookupIdentity` for the CLI's current PID so a persisted maintenance lease can
be inspected during recovery. Preview requires no process lookup. Handle
discovery and registration failures on stderr with nonzero status.
The pool verifier checks worktree identity and health without acquiring
the locks. The cleanup handler itself holds the locks throughout apply.

The handler writes version 1 reports to stdout. A refusal has empty stdout.
A partial apply reports the original estimates and per-path failures on
stdout in JSON mode, repeats the diagnostics on stderr and returns nonzero.
Plain output lists the estimated bytes and paths. An empty inventory is a
valid report for both preview and apply. For the integration smoke, pause
the queue before preview. To exercise deletion, register a fixture output and
invoke `clean --apply --json` explicitly.

The store permits `resume` while maintenance owns the builder. Dispatch
stays gated by the lease, and may resume once cleanup releases it. A process
killed while holding the lease leaves recovery evidence in the state store.

The GUI sends `--if-preview` on every apply. Older CLI previews without a
token are read-only. When an apply returns a structured partial report with
a nonzero exit status, the GUI shows the path failures and retains stderr.
