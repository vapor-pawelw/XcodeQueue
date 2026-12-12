# Research: existing projects and patterns

Reviewed on 2026-12-10. These projects are design references, not approved dependencies.
Project claims below are from their public README/docs and have not been independently
validated against the target application.

## Shortlist

### `xcslot` — warm Xcode slots and APFS source mirrors

- Repository: <https://github.com/ertembiyik/xcslot>
- License: MIT. GitHub metadata showed 150 stars and release `v0.1.11` on 2026-12-09;
  repository activity was current on 2026-12-10.
- Design: stable, fixed-path slots; mirrors worktree contents into a slot; uses APFS
  clones for source/product copies; each slot has separate DerivedData; limits slots and
  concurrent builds; reports status and retains logs; optional Claude Code hook and
  skill.
- Useful ideas: do not rewrite Xcode's build database; keep build paths stable; write
  only changed file contents so timestamps survive; make waiting/status explicit; cap
  persistent cache/slot growth; capture generated outputs and identify source edits made
  during the build.
- Risks/questions for this repo: Xcode-oriented rather than Bazel-aware; currently
  permits multiple slots/builds by default, while our initial policy should be one job;
  explicitly configure ignored local inputs; must verify LFS pointers/materialized
  contents, project generation, Vendor assets, workspace-root assumptions, and repo
  scripts. It builds a mirror, not a shared source checkout.
- References: [How it works](https://github.com/ertembiyik/xcslot/blob/main/docs/how-it-works.md),
  [Configuration](https://github.com/ertembiyik/xcslot/blob/main/docs/configuration.md),
  [Installation and agent integration](https://github.com/ertembiyik/xcslot/blob/main/docs/installation.md).

### `xbq` — serial Xcode queue through a shared checkout

- Repository: <https://github.com/a-ulkhan/xbq>
- GitHub metadata showed release `v0.6.0` (2026-04-16), with activity through
  2026-05-28. The published package metadata for `xcode-build-queue@0.6.1` declares
  MIT and points to this repository; verify the exact source/tag/license before use.
- Design: agents work in worktrees; queue snapshots current changes and builds/tests
  serially in a configured main repo; includes status/logs, a daemon, and Claude-specific
  instructions/fleet management.
- Useful ideas: queue the *source state*, not just a shell command; return results to
  the submitting task; use detached, traceable source revisions; make status and logs
  first-class; inject workflow guidance when creating worktrees.
- Risks/questions: source repo documentation and package metadata should be reconciled;
  the project is Xcode-specific and branded around Claude; auditing is required for
  staged/unstaged/untracked/ignored changes, secrets, LFS smudge and restoration after
  interruption. Do not allow cleanup commands to remove user worktrees automatically.
- Reference: [README](https://github.com/a-ulkhan/xbq/blob/main/README.md),
  [package metadata](https://github.com/a-ulkhan/xbq/blob/main/package.json).

### `lock` — machine-wide queue and optional GUI

- Repository: <https://github.com/DylanVann/lock>
- License: MIT. Public repository showed a small project (2 stars at review) with a
  recent commit from 2026-10-05. No release was listed at review.
- Design: process-based queue; strict FIFO behavior; shared/exclusive/light jobs;
  wait/run timeouts; command status/log metadata; process-group cancellation and guard
  behavior; optional AppKit/GPUI GUI and menu bar; no always-running daemon.
- Useful ideas: separate queue wait timeout from execution timeout; identify jobs by
  PID plus process start time; guard against a coordinator dying while children survive;
  expose cancellation, status, queue position, and machine-readable state; avoid
  deadlocks in nested queue requests.
- Risks/questions: it schedules commands but does not snapshot or relocate source; its
  agent-enforcement page is explicitly a proposal, not implemented; macOS build tools
  such as `xcodebuild` do not participate in its GNU make jobserver, so a single build
  slot is still needed to bound heavy builds. A wrapper must not hold one lock while
  waiting for a second lock.
- References: [README](https://github.com/DylanVann/lock),
  [agent instructions](https://github.com/DylanVann/lock/blob/main/docs/agent-instructions.md),
  [agent enforcement proposal](https://github.com/DylanVann/lock/blob/main/docs/agent-enforcement.md).

### `VibeChard` — isolated per-task Apple builds

- Repository: <https://github.com/Maples7/VibeChard>
- License: Apache-2.0. GitHub metadata showed release `v1.4.0` (2026-11-18).
- Design: task worktrees with isolated DerivedData, SwiftPM/module caches, result bundles,
  simulators, and PATH shims.
- Useful ideas: intercept build invocations at the process boundary; isolate simulator
  state; account for `swift`, `xcrun`, and tools that call `xcodebuild` internally; provide
  explicit task state and cleanup checks.
- Why it is not the initial fit: per-worktree build state and parallel builds conflict
  with our preference for a single warm build context and serialized local verification.

## Patterns worth reusing

1. **Stable build paths preserve incremental state.** `xcslot` keeps a fixed slot path;
   this supports a stable dedicated builder as well as fixed build slots.
2. **Bound concurrency rather than sharing mutable build directories.** The initial
   policy should be one queued top-level build. Do not share one DerivedData/output base
   across simultaneous writers.
3. **Snapshot identity and build result belong together.** `xbq`'s key idea is source
   handoff; our version needs stronger exactness, LFS coverage, and crash recovery.
4. **Queue state should outlive any one agent process.** Job status, logs, terminal
   outcome, timeout, cancellation, and stale-owner recovery should be inspectable.
5. **GUI should be a client of the queue.** Do not make a GUI the scheduler or single
   point of recovery. Start with CLI and machine-readable state; select/reuse a GUI only
   after the queue API/state model is stable.
6. **Hooks complement instructions.** A pre-command hook can catch common bypasses, but
   any design must state its coverage and false-positive/fail-open policy.

## Initial conclusion

No reviewed tool is a proven drop-in for this repo's combination of Git LFS, Xcode,
Steve, Bazel 9, and a reserved stable build workspace. The most promising route is a
small repo-specific source-snapshot/build adapter, borrowing queue/recovery/UI patterns
from `lock`, fixed-path and APFS mirror ideas from `xcslot`, and job-to-source traceability
from `xbq`. Before implementing an adapter, prototype source capture and LFS behavior
against one representative real build.

