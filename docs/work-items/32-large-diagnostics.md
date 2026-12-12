# XQ-32 · Large asset failures and durable queue capacity

A single failed LFS check can describe thousands of paths. Keep the queue
usable for inspection, cancellation and recovery even when the report is much
larger than a normal job. See the [state contract](contract.md) and
[offline asset check](06-lfs-assets.md).

## Reading a report

- Small failures keep their existing diagnostics. For a large failure the
  worker retains up to 16 complete records in materializer order, subject to
  an 8 KiB compact JSON budget including escaping. The job message states how
  many were shown and the total collected. If even the first record is too
  large, the message previews its path without inventing a shorter path or
  object ID in the structured data.
- `xq wait JOB`, `xq status JOB` and queue status share that sample. The job
  hint gives the full report's absolute path. Long asset and configuration
  errors have a UTF-8-safe 1 KiB preview plus a shortening notice. A cancelled
  check reports only the failures observed before cancellation.
- The full report lives at `<state_dir>/job-N-assets.jsonl`. Its first JSON
  line contains `job_id`, `commit`, `total` and the original `error`. Each
  subsequent line is a complete `asset_diagnostics` entry. With `jq`
  installed, inspect a report for job 12 using the following commands.

```sh
state_dir=$(xq doctor --json | jq -r '.state_dir')
jq -r 'select(.path != null) | [.object_id, .path] | @tsv' "$state_dir/job-12-assets.jsonl"
```

The worker streams the report to a private 0600 file in the queue directory,
syncs it and publishes it with an exclusive hard link. Existing entries,
including symlinks, are left untouched. If publication fails, the job says the
full report was unavailable. Restoration and finalization still run. An unsafe
restore keeps the recovery block and source ref. Reports can include sensitive
paths and error text. They remain local and have no automatic retention limit.

Older jobs can already have an entire list in state, sometimes joined into a
single error message. The aggregate queue view previews those records and
limits the legacy LFS message to a 4 KiB prefix plus a notice, even when there
are no structured records. It points to `xq status JOB --json` for the
original data. Historical state, individual job output and existing schema
versions stay intact. The bound is per failure. A sufficiently long queue or
large argv can still produce a large aggregate response.

## State limits and recovery

- The reader and writer both enforce 64 MiB. Small states remain indented.
  Above 1 MiB of formatted output, the store uses compact JSON. It measures
  the actual encoded bytes before creating a replacement. A refused write
  leaves the prior revision readable, including its leases and history.
- New admissions must leave 2 MiB for transitions and 32 KiB per unfinished
  job, including the candidate. This accommodates multiple queued failures,
  timestamps, journals and recovery blocks. An idempotent retry of an existing
  request needs no additional capacity. The CLI uses its normal unused-ref
  cleanup on an admission refusal.
- Already-full legacy histories and exceptionally large non-asset errors
  can still exhaust the hard limit. Let pending work finish when possible
  and try a smaller request. If history alone fills the budget, preserve the
  state directory and refs for migration. There is no automatic history
  pruning. Builder cleanup does not reclaim this capacity.
- A reader opens and checks the regular state file under the shared lock,
  then decodes that immutable revision after releasing the lock. A concurrent
  writer may commit while the reader decodes. The next snapshot sees the new
  revision. Writers retain the exclusive lock through their entire transaction.

## Verification

A disposable macOS repository with 20,866 missing pointer paths on one commit
produced a 4,558-byte wait response, 6,241-byte queue JSON, 5,976-byte individual
job JSON and 7,918 bytes of state. All 20,866 paths and SHA-256 IDs matched the
6,236,972-byte private report. These sizes depend on the fixture and paths.

With a 65,909,634-byte compact legacy fixture, a new submission was refused
without changing state or earlier refs. Replay returned the original job.
While a client polled with `wait`, a previously admitted job completed in one
run and was cancelled before launch in a separate guarded-abort run. Both
preserved the earlier history and restored the checkout. A separate rewrite
at exactly 67,108,864 bytes remained readable. A cancellation that would
have exceeded that limit failed without changing the state file or queue ref.

```sh
go test ./...
go test -race ./internal/runner ./internal/store ./internal/cli
```
