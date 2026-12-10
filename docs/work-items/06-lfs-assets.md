# XQ-06 · LFS asset preflight

**Input** · [Foundation](01-foundation.md).
**Handoff** · [Runner](09-runner.md), [target Mac verification](19-target-mac.md).

**Own** · `internal/assets/` and its fixtures.

After detached staging, discover LFS-tracked files in the staged commit and
materialize required paths from the shared local LFS store. Use an explicit required
path configuration when provided; otherwise check the commit's LFS paths. A repo
with no LFS pointers can pass without an LFS executable. Report missing objects by
path and object ID, with a manual fetch hint. Never invoke network fetch while the
build slot is held. Make checkout cancellation-aware and verify required paths are
payloads, not remaining pointers. Avoid rewriting assets already materialized for
the requested object.

**Accept** · Cover a non-LFS repo, cached object materialization, missing object,
matching existing content and cancellation. A missing required payload keeps the
build command from launching. If Git LFS is unavailable locally, supply fixtures
and record the real LFS test as pending.
