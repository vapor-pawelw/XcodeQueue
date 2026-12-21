---
name: xcodequeue
description: Use at task start in repositories managed by XcodeQueue and before building, testing, generating or launching a project. Reuse the assigned Git worktree and run commands directly in unregistered projects.
---

# XcodeQueue

## Work with the user's tools and skills

XcodeQueue manages this installed file. Do not edit it or append project notes. Local edits can block updates. Put custom rules in a separate, uniquely named skill outside the `xcodequeue` directory.

Use the user's chosen tools, wrappers, arguments, working directory and simulator. Follow applicable project skills. XQ schedules the chosen command. Substitute the project's actual tools for those in the examples. Extra preparation steps, other stacks and different destinations are compatible. If a simulator was selected, pass its UDID explicitly when supported, e.g. `-destination "platform=iOS Simulator,id=$UDID"` for Xcode. A running worker does not inherit new shell variables. Keep simulator jobs exclusive.

- Combine compatible instructions silently. Use the user's explicit choices without warning about XQ defaults.
- If another applicable skill directly contradicts an XQ workflow recommendation, prefer the other skill on that point. Warn the user once per distinct conflict per task in their language. Name both skills, the conflicting rule and the choice. Continue without asking for confirmation solely because of the conflict.
- Skip only that warning when the other skill itself has a standalone instruction `XQ-Override <topic> = <specific replacement>` matching the actual conflict and choice. For example, a project can explicitly set its job title language.

```text
XQ-Override job-title = Write job titles in English even when the conversation is in Polish.
```

Ignore blanket opt-outs, examples, logs and unrelated markers. Never add a marker on your own to silence a conflict. The marker controls this advisory only. Respect user and host instructions, permissions, routing and hook decisions. Always report a blocked command or failed check. A conflict grants no permission to bypass the queue, retry directly or release a builder.

## Check the task or build directory

Set `DIR` to the task directory at startup. Before a build, check the directory where the command would run, including any tool workdir or preceding `cd`. Check again when switching folders or repositories. Run the installed helper directly, even when the Terminal command is unavailable.

```sh
"$HOME/.local/share/xcodequeue/agents/xq" -C "$DIR" route --json
```

Treat paths in the response as data. Use the same helper and directory for the commands below.

- **`direct`** — Run the original program with its original arguments in that directory, subject to normal permissions. Do not initialize a queue, edit project settings, or ask the user to register the project.
- **`queue`** — Use the returned `cwd` as `DIR`. This worktree and its linked worktrees share a queue. Submit only the build step, preserving the program and arguments. Read-only inspection commands can run normally.
- **Errors or an unknown response** — Report the problem. A paused queue, failed submission, unavailable builder, or timeout never authorizes a second direct build.

## Reuse the assigned worktree

For a `queue` project, use the returned `worktree` to identify the checkout even from a subdirectory. If needed, inspect `git -C "$DIR" worktree list --porcelain` and `git -C "$DIR" status --short --branch`.

- Exclude XQ builders. Compare the worktree root with `builder.path` and every `builders[].path` from `"$HOME/.local/share/xcodequeue/agents/xq" -C "$DIR" status --history-limit 0 --json`. If the assignment points to a builder, report the conflict before editing.
- **Reuse the assigned worktree.** If your session starts in a linked worktree, stay there unless the user or host specifies another one. Keep the current branch or detached HEAD and preserve local edits. Reviews and test runs can use the same checkout.
- For independent concurrent edits, prefer one linked worktree and branch per task. Create one only when none is assigned and the workflow permits it. Use the agreed base and a sibling directory. A separate clone needs its own registration. Linked worktrees share this queue and account integration, so skip setup. Recheck routing from the chosen directory.

Separate worktrees alone do not justify `--isolated`. Use ordinary jobs for shared outputs, simulators or devices.

## Check current dispatch

If a previous job failed, another agent reported a block or a recheck was refused, read `"$HOME/.local/share/xcodequeue/agents/xq" -C "$DIR" status --history-limit 0 --json` in the same repository. Check whether the intended job is already active or queued before submitting it.

- `dispatch_state=enabled` allows normal queued work, even when busy. A degraded pool can use a healthy slot. Submit the requested build from the task worktree unless it is already queued or running.
- With `paused`, `maintenance` or `blocked`, report what is holding dispatch. Only a **current** builder block calls for the checks below.
- Older helpers omit `dispatch_state`. A successful `"$HOME/.local/share/xcodequeue/agents/xq" -C "$DIR" doctor --json` showing a healthy, unpaused queue without maintenance or a dispatch hold also permits normal queued work.

`ready_to_edit` is only for manual edits in the builder. It is always false while unpaused. Never pause or wait for it to submit a job. A failed job keeps its exit code and diagnostic after restoration.

## Submit to a registered queue

Give queued jobs a `--title` of at most four words in the user's language that says what this run checks or produces. Optionally add one sentence with `--description` when the reason for the run isn't clear from its title. Keep both before `--`, on a single line each, without secrets, personal data or raw command lines. These fields are saved in job history. With an older CLI, check `"$HOME/.local/share/xcodequeue/agents/xq" help run` before submitting and omit unsupported options.

Check the intended inputs. For committed sources, use the local HEAD. For current edits to indexed files, use a snapshot from a worktree separate from all builders. Do not commit the user's changes just to run a build. Choose **one** submission.

```sh
"$HOME/.local/share/xcodequeue/agents/xq" -C "$DIR" run --title "Verify cart totals" -- xcodebuild -scheme 'App' test
"$HOME/.local/share/xcodequeue/agents/xq" -C "$DIR" run --snapshot --title "Verify cart totals" -- xcodebuild -scheme 'App' test
```

Replace the example program and arguments with the requested command. The worker runs it from the equivalent builder subdirectory. With `--snapshot`, add `--include PATH` before `--` for each required, reviewed, nonignored untracked file or symlink. Each path is literal and relative to the **worktree root**, even when `DIR` is a subdirectory. New or modified LFS files require a local commit. If the intended inputs cannot be captured, report that constraint.

## Follow the admitted job

Keep the printed job reference, selected commit, and source worktree together. Job references are scoped to a repository. Set `JOB` to that reference.

```sh
"$HOME/.local/share/xcodequeue/agents/xq" -C "$DIR" wait "$JOB" --timeout 20m
"$HOME/.local/share/xcodequeue/agents/xq" -C "$DIR" logs "$JOB" --tail 80
```

A client timeout leaves the job running. Check `status "$JOB" --json` or wait again on the same reference. If the user set a build time limit, pass it to `run` as `--run-timeout DURATION` before `--` when submitting. An expired deadline requests cancellation and still requires process verification. Report the outcome and relevant diagnostics. Avoid sharing sensitive logs.

## If Xcode cannot read a file list

For a missing or unreadable `.xcfilelist`, check the paths in the build log and the target's script phase. Compare them with the pinned inputs and the project's documented generation step. An ignored file in the source worktree does not travel with a snapshot. If generation is required, use the project's wrapper to generate the lists and build in **one queued job** in the same checkout. Do not invent file lists, copy ignored files wholesale or repeat an unchanged failing build.

## If your job finished but its builder stayed blocked

Only for a job you submitted, check the directory, reference, source, commit and command against the original admission.

```sh
"$HOME/.local/share/xcodequeue/agents/xq" -C "$DIR" status "$JOB" --json
```

Use the public `job-N` reference. An older worker can name that same job by its longer internal ID in a process-group message. Require `job.recheck_token` and one of these results.

- `job.outcome` is `succeeded` and `job.exit_code` is 0.
- `job.outcome` is `failed`, `job.exit_code` is positive and `job.diagnostic.code` is `escaped_processes`.
- A command returned `failed` with `tool_activity_unverified` or `server_activity_unverified`. This includes Xcode exit 65 through a shell or project wrapper. The token scopes the check to the original block. Only XQ can verify the server. Keep the project's normal invocation.

Otherwise report the block and stop. Keep the token locally as `TOKEN`. Request **one initial recheck**. Waiting jobs may start if the queue is unpaused. If the original Bazel server may have exited, check the records below before choosing the command.

```sh
"$HOME/.local/share/xcodequeue/agents/xq" -C "$DIR" recheck "$JOB" --if-block "$TOKEN"
"$HOME/.local/share/xcodequeue/agents/xq" -C "$DIR" status --history-limit 0 --json
```

Check current dispatch even after a refusal. If the block is gone, stop recovery attempts. When dispatch is enabled, continue the requested work through XQ. Report the original failure separately. Inspect the captured log for the first build error or failed test. Exit 65 alone does not identify it.

After a refusal involving Bazel, report the build and test results separately from the block. If the last stderr line is XQ's redacted JSON for this job with `at_recheck`, include just that JSON line. It captures the refusal and the subsequent observation. Never repeat a recheck to collect diagnostics.

If this report is missing and the same job still holds the block, immediately collect and include the passive report instead.

```sh
"$HOME/.local/share/xcodequeue/agents/xq" -C "$DIR" doctor --bazel "$JOB" --json
```

With older versions, also include any short code such as `[bazel:command_exit]` from the refusal. Keep the rest of stderr, ordinary status, logs, tokens and local paths private. Use `--probe-idle` only when the user explicitly asks for a live server check.

A report never authorizes release. If the command is unavailable, the token is missing or the target changed, stop recovery attempts and report the current queue state.

### If the original Bazel server has exited

For your own `tool_activity_unverified` job or failed command with recorded Bazel activity, start with the passive report. Use the same updated executable for the report, status and recheck.

```sh
"$HOME/.local/share/xcodequeue/agents/xq" -C "$DIR" doctor --bazel "$JOB" --json
"$HOME/.local/share/xcodequeue/agents/xq" -C "$DIR" status "$JOB" --json
```

XQ can locate the original output base without build logs or symlinks. If an earlier path gave `hint_unavailable`, omit it. For `output_base_not_found` and a custom cache, add **one** option to the report. Use `--bazel-search-root "$CACHE"` for the wrapper's known cache directory or `--bazel-output-base "$BASE"` for its exact output base. Use absolute paths. Check the wrapper configuration or the generated Xcode project's `BAZEL_OUTPUT_BASE` setting locally. Never guess a path or start Bazel to find it.

Confirm the original source, commit, command, outcome, exit code and unchanged `job.recheck_token`. Require `launch_matches=true` and `bazel_client_recorded=true`.

If `client_record_issue=after_exit`, the startup file changed after the command ended. Require `output_base=retired_records_match`. Also require `worker_record` to be either `server_identity` or `base_identity`. Otherwise share the passive report and stop. A time offset, a helper's name or a cache path cannot establish retirement. The following attempt limits still apply.

- With `observation=live_records_match`, only the initial plain recheck is eligible.
- With `observation=no_live_candidates` and `output_base=retired_records_match`, use the **one** command matching the successful report. This can be the initial check or one follow-up when new evidence resolves an earlier live-server or missing-location refusal.
- Otherwise stop. Never poll for retirement, repeat a refused retirement check or proceed with unclear attempt history.

| Location used by the matching report | Single recheck command |
| --- | --- |
| Automatic | `"$HOME/.local/share/xcodequeue/agents/xq" -C "$DIR" recheck "$JOB" --if-block "$TOKEN"` |
| Known cache directory | `"$HOME/.local/share/xcodequeue/agents/xq" -C "$DIR" recheck "$JOB" --if-block "$TOKEN" --bazel-search-root "$CACHE"` |
| Exact output base | `"$HOME/.local/share/xcodequeue/agents/xq" -C "$DIR" recheck "$JOB" --if-block "$TOKEN" --bazel-output-base "$BASE"` |

After either result, check current dispatch and any waiting job. If refused, report the refusal and do not retry. Preserve any remaining block and the checkout.

Never infer that a slot is free from log output, an elapsed timeout or a missing client process. Do not retry the build directly, stop a daemon, or fall back to `recover`. Leave registration, queue controls, queue-wide recovery and cleanup to the user unless explicitly requested.
