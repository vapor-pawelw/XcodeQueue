# XQ-25 · Four macOS GUI design iterations

Depends on [24](24-setup-status-ux.md). The user wants a more polished,
minimal interface for the native app, especially first run and the queue view.
Make queue status, the current job, its output, and everyday actions easy to
find. Give a clear next action on a fresh install and keep safety-critical
information visible when it matters. Move secondary maintenance, advanced
settings, and rare or context-dependent actions behind a sensible menu or
disclosure. Keep their entry points easy to understand. Use
[the CLI contract](contract.md) as the behavior boundary.

## Rounds

| Round | Reviewer | Focus |
| --- | --- | --- |
| 1 | Claude Opus 5.5 | Native visual direction, hierarchy and first-run flow |
| 2 | GPT-6.2 Sol | Main queue, job details, scanability and actions |
| 3 | Claude Opus 5.5 | Whole-app consistency and polish after the first two rounds |
| 4 | GPT-6.2 Sol | Accessibility, resizing, edge states and remaining UI issues |

Review the latest accepted UI, including the previous rounds. Look at native
screenshots and the code behind them. Report distinct, prioritized findings
with visual or behavioral evidence and the expected user benefit. Inspect
other screens where needed to understand each finding.

One GPT-6.2 Sol High implementer evaluates each round's findings and adjusts
the app between rounds. Maintain a ledger of accepted, rejected and already
resolved findings and their evidence. Consolidate overlapping findings and
confirm each fix is made once. While reviewing the diff, also check for
accidentally duplicated UI copy, equivalent actions, view components and
state logic. Preserve distinct controls where their location serves a
different navigation need. Prefer existing components and source-of-truth
state. Give a reason when deciding against a finding.

## Acceptance

- Use the native app with isolated fixtures to review onboarding, an empty
  queue, a populated queue, relevant diagnostic states and settings. Check
  compact and regular windows and both color appearances where practical.
  Keep real preferences, shell files, clipboard, and repositories isolated.
- Preserve the bundled CLI, queue state and safety, the explicit setup
  confirmation, repository-scoped agent installs, job references and
  existing keyboard and swipe navigation. No CLI contract change is planned.
- Show fewer redundant labels and actions. Use clear hierarchy, concise
  action copy and accessible labels. Keep the queue and captured output
  readable in the available space.
- After all four rounds, a separate GPT-6.2 Sol High agent checks the
  cumulative changes against the original and the ledger, exercises native
  behavior and tests, and fixes regressions before handoff. Provide final
  screenshots, commands and results, commit IDs, and gaps.
