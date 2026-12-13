## Project builds and runs

Use the `xcodequeue` skill at task start and for builds, tests, generation and launches. Reuse the assigned worktree, including a detached checkout. Only create a separate linked worktree for independent parallel edits when none is assigned and the workflow permits it. Keep edits out of XQ builders.

From the task worktree, submit local `HEAD` with `xq run -- PROGRAM ARG...` or capture current tracked edits with `xq run --snapshot -- PROGRAM ARG...`. Keep the returned `job-N` reference, repository, and selected commit. Use `xq status JOB`, `xq logs JOB`, and `xq wait JOB` from the same repository to check progress and get the result. Leave pause, abort, cancellation, resume, recovery, and cleanup to the user unless the task explicitly calls for them.
