# XcodeQueue implementation orchestration

Implement the project by assigning one numbered brief to one agent. Start each
eligible item from the integrated revision containing its dependencies. Use this
file as the scheduling graph. The input and handoff links in each brief explain
what data or interface matters to the individual agent.

## Dependency graph

An item can start as soon as its dependencies are merged and its required checks
pass. Disjoint paths may be worked on concurrently in isolated checkouts. Merge
through one integration branch and re-run affected checks after each merge.

| Item | Depends on | Output |
| --- | --- | --- |
| [01](01-foundation.md) | — | Go project, contract types, seam fixtures |
| [02](02-setup-and-source.md) | 01 | Builder registration and pinned source |
| [03](03-durable-state.md) | 01 | Transactional state and queue transitions |
| [04](04-process-and-logs.md) | 01 | Child supervision, output and cancellation |
| [05](05-checkout-and-restore.md) | 01 | Builder checkout and restoration |
| [06](06-lfs-assets.md) | 01 | LFS asset preflight and materialization |
| [07](07-command-classifier.md) | 01 | Shared command classification |
| [08](08-agent-skill.md) | — | Shared skill and repo instruction templates |
| [09](09-runner.md) | 02, 03, 04, 05, 06 | Background runner and builder lease |
| [10](10-cli.md) | 02, 03 | Core CLI against the shared runner interface |
| [11](11-installer.md) | 01, 08 | Installer against integration manifest format |
| [12](12-claude-adapter.md) | 01, 07 | Claude Code hook and manifest |
| [13](13-codex-adapter.md) | 01, 07 | Codex hook and manifest |
| [14](14-opencode-adapter.md) | 01, 07 | OpenCode hook and manifest |
| [15](15-cleanup.md) | 02, 03 | Dedicated builder cleanup |
| [16](16-gui.md) | 01 | macOS GUI against CLI fixtures |
| [17](17-binary-integration.md) | 07, 09, 10, 11, 12, 13, 14, 15 | Composed binary and embedded assets |
| [18](18-end-to-end.md) | 17 | Automated acceptance and recovery scenarios |
| [19](19-target-mac.md) | 18 | Real repository and client verification |

Start 01 and 08 together. After 01, start 02–07 and 16. Start 11 as soon as 08
also lands. Once 07 lands, the three client adapters can run together. Start 10 and 15 as soon as 02
and 03 land, even if runner dependencies are still in flight. 16 is independent
of the CLI release gate. Once 17 lands, smoke-test the GUI against the real binary
in parallel with 18 if its build target and test Mac are available.

## Follow-up work

Start [20](20-gui-onboarding.md) and [21](21-numbered-job-references.md) in
parallel from the integrated release. Start [22](22-job-presentation.md) after
21 is accepted and merged. Start [23](23-bundled-cli-setup.md) after 20 is
accepted and merged. Exercise GUI onboarding, command-line installation
and job presentation against the composed binary after integration.
[24](24-setup-status-ux.md) refines the setup and empty-state presentation after 23.
[25](25-gui-design-iterations.md) improves the native app in four reviewed
iterations after 24.
[26](26-lfs-performance.md), [27](27-source-snapshot.md) and
[28](28-builder-pool.md) address the target-Mac feedback on LFS cost, local
edits and concurrency. Develop in isolated branches. Integrate 26 first, then
integrate 27 and 28 as their reviews pass. Check snapshot and pool storage
compatibility and behavior against the composed CLI.

For the subsequent work on the pool, worker lifecycle, search and packaging,
use the [implementation index](README.md#queue-and-macos-follow-ups). Check
the combined CLI and GUI with [scripts/check.sh](../../scripts/check.sh)
and the [native window checks](../../gui/README.md#build-and-test).

## Assignment and integration protocol

1. If this directory is still documentation-only, establish a versioned integration
   baseline before creating isolated implementation checkouts. Preserve the planning
   documents and any existing user files.
2. Give the worker its numbered brief, the [shared contract](contract.md), the
   integrated base revision and the dependency outputs named in its brief. Prefer
   brief links to dumping the entire project plan into each assignment.
3. Keep each agent within the paths owned by its item. If the agent needs a change
   outside its scope or to a frozen interface, resolve it centrally before merging
   dependent work. Update the contract and notify affected active tasks.
4. Require the agent to return changed paths, tests and results, contract changes,
   unresolved issues, and any target-Mac verification still pending. Assign an
   independent reviewer the numbered brief, relevant contract and candidate
   revision. Ask the reviewer to inspect the actual diff, run acceptance checks
   and report concise findings with severity and reproduction. The orchestrator
   decides whether to merge and reruns the affected integration checks. Resolve
   critical and high findings before merging, with no cap on correction rounds.
   For lower-severity findings, request up to two correction rounds per item.
   Fix small findings during integration. Merge only after the acceptance criteria
   are met or the unverified portion is explicitly assigned to 19. Report synthetic
   and real Xcode/Bazel runs with the actual tools and repositories used.
5. If an item is blocked, continue launching eligible independent items. Report
   the missing dependency, environment, decision, or permission and the affected
   downstream items. Retry an item on the latest integrated base after the blocker
   is resolved.

## Gates

- **Interface gate after 01.** Review model fields, CLI JSON fixtures, package
  ownership and adapter manifest format before broad parallel work.
- **Integrated CLI gate after 18.** Run the package suite and temporary-repository
  scenarios for FIFO, cancellation at handoff, safe restore, unsafe restore,
  builder modes and installer reruns. Keep cleanup and GUI verification traceable.
- **Target Mac gate after 19.** Record actual Xcode/Steve/Bazel/LFS results and the
  detected Claude Code, Codex and OpenCode versions. Test the dedicated builder first.
  Mark main-worktree and GUI smoke checks separately. If the environment is unavailable,
  run the surrogate checks in XQ-19 and record the real-world checks still pending.
