# XQ-02 · Builder registration and source identity

**Input** · [Foundation](01-foundation.md).
**Handoff** · [Runner](09-runner.md), [CLI](10-cli.md), [cleanup](15-cleanup.md).

**Own** · `internal/repository/` and its fixtures.

Discover the canonical Git common directory, actual main worktree, caller worktree
and caller's repository-relative directory. Set up the fixed dedicated worktree by
default or register the main worktree explicitly. Under a setup lock, repeat setup
without duplicating worktrees and reject an incompatible existing registration.
Create the dedicated checkout without an implicit LFS transfer. Resolve local HEAD
to a full SHA, collect branch/dirty information and expose idempotent create/delete
operations for queue-owned refs. Report any half-created registration without
deleting user paths. Keep setup and job checkout as separate operations.

**Accept** · Temporary Git repo with linked worktree verifies canonical queue ID
from both paths, both selection modes, repeated setup, pinning of a local-only and
subsequently moved commit, and unchanged caller branch, index and working files.
