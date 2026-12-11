# XQ-27 · Optional snapshot of worktree edits

Preserve the current HEAD-only submission by default. Add explicit
`xq run --snapshot` for iterative local builds. See [source selection](02-setup-and-source.md)
and [guarded queue operations](contract.md).

## Deliverable

- Capture the current bytes of tracked files, including edits and deletions,
  from the submitting worktree during admission. Document staging and untracked
  behavior and provide explicit inclusion for selected untracked paths if it
  fits safely. Exclude ignored files and baseline untracked files by default.
- Submit an immutable Git tree through existing commit pinning, with
  `HEAD` as parent. The user's branch, actual index and worktree contents remain
  untouched. Subsequent edits do not change the job. Preserve commit attribution,
  output, request-ID behavior, pin lifetimes and recoverability from uncertain
  admission. Handle unsupported changed submodule or LFS cases explicitly where
  necessary to avoid silently building stale bytes.
- Own CLI submission/options, repository source selection and their directly
  related tests and documentation. Integrate with stable numeric job references
  and existing agent-facing instructions.

## Acceptance

Use real temporary Git repositories and a linked worktree. Cover tracked edits,
deletions, staged and unstaged states, untracked and ignored paths, clean-source
submission, edits after admission, retry, and failures. Confirm unchanged branch,
index and working files. The composed CLI must build the captured content, and
the default path must still use only HEAD.
