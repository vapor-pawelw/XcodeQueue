# XcodeQueue work items

Each numbered file is a brief for one implementation agent. It gives the agent its
inputs, file ownership, deliverable and acceptance checks. Read [the shared
contract](contract.md) and the files linked from your item. The [orchestrator
brief](orchestrator.md) contains the complete dependency graph and release gates.

The CLI, all three builder configurations and cancellation run on temporary Git repositories in
the automated suite. The target application build and live agent-client smoke
checks run separately on the target Mac.
If the checkout is unavailable, XQ-19 exercises an isolated surrogate repository
and records which checks still require the real repository or clients.

## Queue and macOS follow-ups

| Area | Implementation and checks |
| --- | --- |
| Builder selection | [29 – macOS setup](../../gui/README.md#setup), [46 – conditional promotion](46-conditional-pool.md), [parallel Xcode fixture](../validation/parallel-xcode.md) |
| Worker lifetime | [30 – recovery and deadlines](../../internal/runner/README.md#waiting-deadlines-and-ownership), [37 – concurrent snapshots](37-snapshot-activation.md), [38 – resume and toolchains](38-resume-environment.md) |
| Logs and diagnostics | [31 – live output](../../README.md#state-logs-and-cleanup), [32 – large LFS reports](32-large-diagnostics.md), [34 – search](34-search.md), [48 – log depth](48-output-depth.md) |
| Large queues | [33 – GUI refresh](33-gui-performance.md), [43 – history limits](43-queue-history.md), [47 – automatic fallback](47-large-history.md) |
| Workspace integrity | [35 – cleanup](35-guarded-cleanup.md), [36 – Git contention](36-checkout-contention.md), [41 – checkout identity](41-builder-identity.md), [49 – LFS writes](49-lfs-checkout-lock.md), [50 – edit clearance](50-edit-clearance.md) |
| Installation | [39 – packaging](39-packaging.md), [44 – Terminal verification](44-shell-verification.md) |
| Everyday controls | [40 – recent projects](40-repositories.md), [42 – cancellation](42-queued-cancellation.md), [52 – pause and resume](52-dispatch-controls.md) |
| Agent workflows | [45 – job context](45-job-context.md), [51 – snapshot guidance](51-agent-guidance.md) |
