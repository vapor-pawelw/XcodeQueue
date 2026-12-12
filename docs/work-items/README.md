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
