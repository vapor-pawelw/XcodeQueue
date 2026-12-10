# XQ-05 · Builder checkout and restoration

**Input** · [Foundation](01-foundation.md).
**Handoff** · [Runner](09-runner.md).

**Own** · `internal/checkout/` and its Git fixtures.

Implement preflight, recorded original checkout and detached staging of the pinned
commit, with implicit LFS downloads disabled. Reject dirty tracked files and unsafe
untracked collisions before staging. Restore the original branch or detached SHA
only when safe. If the branch moved, filesystem changed, or restoration is
uncertain, preserve user content and return a blocked diagnostic. Unknown generated
files must never be treated as disposable. Expose enough phase results for journaled
recovery; the runner owns the journal and lease.

**Accept** · Fixtures cover both builder modes, clean restore, staged/unstaged/untracked
collision, branch movement, staged failure, and cancellation between checkout and
build. A failed operation does not rewrite user edits or task worktrees.
