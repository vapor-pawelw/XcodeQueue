# XQ-43 · Queue history in status

Use `xq status --history-limit N [--json]` to keep every active and queued job
plus the last N completed jobs by admission sequence. Results stay in admission
order, even when jobs finish out of order across builder slots.

```sh
xq status --history-limit 0
xq status --history-limit 50 --json
```

Zero shows only active and queued jobs. For example, if `job-2` is running,
`job-4` is queued and `job-1`, `job-3` and `job-5` have finished, a limit of 1
returns `job-2`, `job-4` and `job-5`. The human report states how many jobs were
omitted. JSON adds `"omitted_history": 2` in this example. The field is absent
when nothing was omitted. An empty result still has `"jobs": []`.

The limit must be a non-negative integer. Combining it with `status JOB` is a
usage error. Plain `xq status` and `xq status --json` still show the full queue.
Single-builder and pool reports keep schema versions 1 and 2, respectively.
Filtering leaves stored history, job references and logs intact.

## Read behavior

The CLI reuses the initial validated snapshot for command dispatch and
`doctor`. The store still reads and validates the whole state file. The limit
reduces the number of job reports built and printed. It leaves worktree
verification, independent pool slot checks, later wait polls, control
transactions and pin reconciliation in place.

Run the focused checks with `go test ./internal/cli -run 'HistoryLimit|InitialSnapshot'`.
