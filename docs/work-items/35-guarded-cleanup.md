# XQ-35 · Guarded cleanup of builder outputs

This extends [dedicated cleanup](15-cleanup.md) and the [builder pool](28-builder-pool.md).
The worker records ownership when it creates a slot directory. Cleanup
requires an explicit request on a paused, idle, verified dedicated queue.
One maintenance lease covers the whole pool.
Apply also holds the checkout mutation locks until deletion ends, including
those for slots with no outputs. A surviving Git process that retains any
lock blocks both direct and guarded apply. A legacy single builder can lack
a lock. Cleanup uses the primary lock when present and never creates one.

## Ownership

The worker creates `$XQ_SLOT_OUTPUT_DIR` under the queue's private output
root. Each newly created directory receives an empty ownership marker.
Its device and inode and those of the directory are recorded in a separate
per-slot file in queue state. Existing directories remain usable without
being adopted. A missing or mismatched marker or a replaced slot directory
prevents automatic cleanup. An interrupted registration can leave an
unregistered directory. Neither previews nor later jobs claim it.

The [explicit inventory](../../internal/cleanup/README.md#custom-inventory)
still works for dedicated queues and pools. It takes precedence for a
matching name. It is trusted local configuration and authorizes removal by
name, so add only outputs the queue owns. Slot creation never edits it.
All contents of a registered directory are disposable. Keep personal files
and shared caches elsewhere. Top-level symlinks, nested Git metadata and
filesystem crossings are refused. Descendant symlinks are unlinked without
following their targets.

For example, Swift package checkouts under
`$XQ_SLOT_OUTPUT_DIR/SourcePackages/checkouts` can contain a `.git` file or
directory. A single such entry blocks **the entire preview and guarded
apply**, including unrelated slots and custom entries. Direct apply can
remove other eligible outputs while reporting the protected directory as
a failure. Keep package checkouts in a separate, per-slot location outside
registered outputs when the rest of the build should be cleanable.

Before removing a worker-registered slot, cleanup preserves its empty marker
with a temporary hard link in the output parent. If the parent is read-only
or the filesystem cannot create the link, the slot and its contents stay
intact and the report identifies the failed path. If final directory removal
fails, cleanup tries to restore the original marker to the same directory.
It never overwrites a new marker or registers a replacement directory.
After correcting permissions, review a fresh preview before retrying.

## CLI and GUI

1. Run `xq pause` and wait for `ready_to_edit` in `xq status --json`.
2. Run `xq clean --json`. Review the listed directories and files. Estimates
   count logical bytes of regular files before deletion.
3. Use the exact `preview_token` from that response in
   `xq clean --apply --if-preview TOKEN --json`. On a mismatch, inspect
   a new preview before trying again.

The optional token extends the version 1 preview. Apply recomputes the plan
under the lease. A stale token, wrong repository or inspection error refuses
the entire guarded request with nonzero status, a diagnostic on stderr and
empty stdout. A direct `xq clean --apply` retains its existing behavior of
using the latest inventory and reporting per-path failures.

The GUI binds its delete action to the displayed preview and passes that
token explicitly. Switching repositories or executables, even away and
back, or dismissing the sheet invalidates the session. A late response
cannot reopen the sheet or trigger a new queue read. Dismissal cannot undo
an apply already sent to xq. A partial apply shows per-path failures and
the CLI diagnostics. With an older CLI, review is read-only. Upgrade xq
or select the bundled copy under Settings → Advanced and preview again.

## Token limits

The token is a deterministic SHA-256 digest. It binds the registration
to the physical Git common directory, main worktree when present, each
builder root, its Git administration directory and any checkout lock.
Swapping a checkout at an unchanged path invalidates approval. The digest
also covers the state and output-root identities, sorted effective inventory,
and paths, device/inode identities, modes, sizes and modification times
observed during the directory walk. Treat it as opaque. An unchanged plan
can yield the same token again. It has no expiry, conveys no permission
and does not authenticate the CLI. A same-size edit that preserves all
observed metadata can go undetected.

The lease excludes cooperating queue work. It cannot prevent another process
from mutating the filesystem during inspection or deletion. Keep external
writers away. Checkout identities and all top-level candidates are checked
again before guarded deletion starts. Removal itself is not transactional.
Permissions, interruption or subsequent changes may leave partial results.
A crash while removing the marker can still leave an unregistered
directory. Inspect any such leftovers manually before deciding whether
to register them explicitly.

## Verification

```sh
go test -p 2 ./internal/cleanup
go test -p 2 ./tests/e2e -run '^TestClean' -v
bin=$(mktemp -d)
go build -o "$bin/xq" ./cmd/xq
XQ_BIN="$bin/xq" swift test --package-path gui --filter 'Cleanup|cleanup'
```

The CLI fixture overlaps two isolated marker jobs in separate
`$XQ_SLOT_OUTPUT_DIR/DerivedData` trees. It checks wrong-repository and
stale-token refusals, applies a fresh preview and confirms manually
recreated content survives. The Swift tests drive a real temporary queue
and suspend simulated CLI responses across dismissal and settings changes.
Additional cases replace a repository and linked checkout at unchanged
paths, replace only an administration directory, hold each checkout lock,
and retry a failed deletion after another build reuses the slot.

On macOS with Xcode 27.3 Beta 2, two overlapping builds of a temporary
dependency-free macOS app reproduced the empty preview on `01c8095`.
The upgraded CLI also left those legacy directories unregistered. In a
fresh queue the same builds produced two entries totalling 32,654,646
logical bytes in one run. Adding a three-byte file to the second slot
caused a guarded refusal and left both build markers intact. Confirming
the new preview removed both output directories and kept both checkouts,
job history and edit readiness.
