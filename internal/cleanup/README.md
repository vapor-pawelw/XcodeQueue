# Dedicated builder cleanup

XcodeQueue registers owned outputs in `<state-dir>/cleanup-outputs.json`. This
inventory is local to the registered builder's queue. The producing component
creates its own output below `<state-dir>/cleanup-outputs/` and registers that
exact name and kind. Publish inventory updates by atomic replacement. Keep
the inventory and output root private to the queue. An inventory can be
provisioned directly for an isolated integration fixture.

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
missing inventory or output is treated as empty. A normal registration
starts with no owned outputs. Keep the entries for outputs that a producer
can regenerate after cleanup. The scope excludes any paths inferred from
argv, Git ignores, standard tool cache locations, or directory names alone.
Keep state, job logs, the worktree and shared LFS/Bazel caches outside the
owned output namespace.

Preview reads the inventory and reports logical bytes in regular files.
Apply takes a maintenance lease, rebuilds the plan and verifies candidates
before deletion. Top-level symlinks are refused. Descendant symlinks inside
owned directories are removed as links and their targets are preserved.
The scan refuses nested Git metadata and filesystem device crossings.
Keep output producers coordinated through queue ownership during apply.

## XQ-17 integration

Discover the caller's repository, verify the existing registration through
XQ-02, and bind XQ-03's store to that repository's state directory. Dispatch
the arguments following `clean` to
`cleanup.Run(ctx, args, registration, queueStore, process.LookupIdentity, verifyPoolSlot, stdout, stderr)`
and propagate its exit status. Use the process supervisor's real
`LookupIdentity` for the CLI's current PID so a persisted maintenance lease can
be inspected during recovery. Preview requires no process lookup. Handle
discovery and registration failures on stderr with nonzero status.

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

The GUI currently discards stdout when the CLI exits nonzero. Its failure
view can use the stderr diagnostics as it does today. Showing the structured
partial report requires changing that client path.
