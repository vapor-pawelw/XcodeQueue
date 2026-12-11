# XQ-26 · LFS cost and target-Mac benchmarking

The target repository has about 20,866 LFS paths according to its operator.
Measure this workload on that Mac. Use local fixtures for implementation and
verification. See [LFS assets](06-lfs-assets.md) and [target validation](19-target-mac.md).

The [benchmark guide](../validation/lfs-benchmark.md) has the target-Mac command,
timing definitions and synthetic measurements.

## Deliverable

- Add a repeatable, operator-run benchmark script with documented input syntax.
  Run the operator's usual build command through the queue and report queue wait,
  checkout, LFS preflight, child runtime, restoration and total time as available.
  Separate first and repeated runs. Clearly identify measured versus estimated
  values. Avoid modifying the target configuration or fetching objects
  implicitly. Keep output local and give the operator a small shareable summary.
- Measure a representative synthetic LFS workload with the original and updated
  code. Optimize a demonstrated cost in discovery, hashing or materialization.
  Improve effective scoping for an explicit `lfs-required-paths` list where useful.
  Preserve byte and digest checks, missing/corrupt diagnostics, containment and
  checkout restoration. Shared object caches must remain safe under concurrent
  readers. Leave default asset coverage intact.
- Keep performance telemetry lightweight and useful outside the benchmark.
  Scope owns `internal/assets`, timing instrumentation needed in the runner, and
  the target benchmark and its documentation. Coordinate broad model changes.

## Acceptance

Exercise cold and warm runs with expected checksums, small and large explicit
path sets, missing/corrupt objects and a non-LFS repository. Check the script's
failure behavior on a disposable repository. Document commands, reproducible
timings and which effects still need the real target workload.
