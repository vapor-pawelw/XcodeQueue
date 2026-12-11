# XQ-22 · Readable job titles and history

**Input** · [Numbered job references](21-numbered-job-references.md),
[GUI](16-gui.md), and the [CLI contract](contract.md).

**Own** · GUI job list and detail presentation, its focused tests and instructions.

Use the submitted program and meaningful arguments as the title. Make the
job number, branch and short commit easy to find. Provide a copy action for
the public `job-N` reference and keep full argv and commit visible in the
detail. Label completed jobs as history and keep them available for inspecting
outcomes and logs. Preserve cancel behavior, log following and direct CLI args.

**Accept** · Distinct commands are recognizable in the list and details.
The copied reference resolves through the real CLI and can be sent to the
submitting agent. History retains completed jobs and their output.
