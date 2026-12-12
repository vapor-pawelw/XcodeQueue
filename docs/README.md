# XcodeQueue documentation

Start with the [macOS app and CLI guide](../README.md) to set up a queue,
submit a build or choose between a dedicated builder, a pool of two dedicated
builders and the main worktree. The [desktop app guide](../gui/README.md)
covers the bundled command, Terminal setup, agent discovery and native tests.

## Validate a setup

| Goal | Start here |
| --- | --- |
| Connect agents once and check how each build is routed | [Account integrations and worktrees](validation/agent-routing.md) |
| Measure where a real build spends time | [Queue and Git LFS benchmark](validation/lfs-benchmark.md) |
| Try parallel Xcode builds without touching a project | [Two independent builds in a temporary repository](validation/parallel-xcode.md) |
| Check the CLI against disposable Git repositories | [End-to-end tests](../tests/e2e/README.md) |
| Inspect earlier Xcode, Git LFS, Bazel and simulator results | [Target Mac validation](validation/target-mac.md) |
| Decide which commands a client hook can recognize | [Classifier coverage](../internal/classifier/README.md) |
| Investigate an interrupted job or a blocked builder | [Worker recovery](../internal/runner/README.md) |
| Understand which outputs can be removed | [Cleanup inventory](../internal/cleanup/README.md) |

## Design and development

The [interface contract](work-items/contract.md) describes the current CLI,
JSON, queue ownership and worktree safety rules. The
[work items](work-items/README.md) and [dependency graph](work-items/orchestrator.md)
track implementation and verification.

The original [architecture](architecture.md), [research](research.md),
[edge cases](edge-cases.md) and [implementation plan](plan.md) explain the
design choices. They include proposed behavior and earlier milestones. Check
the contract and the tests for shipped behavior.

## Measuring a large project

An early checkout had 20,826 Git LFS paths and about 3.1 GB of local objects.
A path count alone cannot predict the cost of your build. Measure checkout,
asset verification, child execution and restoration separately. Keep the
repository's existing Xcode and Bazel cache settings while collecting a
baseline. Include only known required paths when narrowing the LFS check.

Start with one dedicated builder. Consider the second only after verifying
that the commands write to independent directories, leave no shared process
activity, and use no common destination. Keep simulator and device work
exclusive. Use the main worktree only if you can keep it free for the queue
and wait for edit clearance before making changes.
