# XQ-21 · Durable job numbers

**Input** · [Durable state](03-durable-state.md), [CLI](10-cli.md),
[End-to-end tests](18-end-to-end.md), and the [CLI contract](contract.md).

**Own** · CLI projection and lookup, affected status fixtures and acceptance tests,
and the user and agent workflow instructions. Preserve internal durable state,
runner interfaces, Git ref names, log paths and recovery evidence.

Use the existing durable admission sequence as a public reference `job-N`.
Print that reference from `xq run`, include it in `status` and control output,
and accept it in `status`, `logs`, `wait` and `cancel`. JSON `id` and
`active_job_id` use the same public reference. Accept previous opaque IDs for
existing jobs. Resolve a public reference to the stored job before using logs,
refs or state transitions. A replay returns the same reference. A repository's
linked worktrees, workers and agent sessions share one counter. Separate Git
repositories each have their own counter.

**Accept** · Real CLI tests show numbers in admission order across separate
clients, a worker restart and linked worktrees. A request retry reuses its
number. Both legacy and public references reach the same job. Numbering has
no effect on the existing pin lifecycle, cancellation and recovery checks.
Document sharing a reference and its repository with the submitting agent.
