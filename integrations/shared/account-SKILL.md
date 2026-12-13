---
name: xcodequeue
description: Use at task start in repositories managed by XcodeQueue and before building, testing, generating or launching a project. Reuse the assigned Git worktree and run commands directly in unregistered projects.
---

# XcodeQueue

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

## Submit to a registered queue

Check the intended inputs. For committed sources, use the local HEAD. For current edits to indexed files, use a snapshot from a worktree separate from all builders. Do not commit the user's changes just to run a build. Choose **one** submission.

```sh
"$HOME/.local/share/xcodequeue/agents/xq" -C "$DIR" run -- xcodebuild -scheme 'App' test
"$HOME/.local/share/xcodequeue/agents/xq" -C "$DIR" run --snapshot -- xcodebuild -scheme 'App' test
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

Require `job.recheck_token` and one of these results.

- `job.outcome` is `succeeded` and `job.exit_code` is 0.
- `job.outcome` is `failed`, `job.exit_code` is positive and `job.diagnostic.code` is `escaped_processes`. A recheck can only restore the checkout once the helpers have exited. Report the original failure even if verification succeeds.

Otherwise report the block and stop. Keep the token locally as `TOKEN` and request **one initial recheck**. XQ verifies the processes and checkout. Waiting jobs may start if the queue is unpaused.

```sh
"$HOME/.local/share/xcodequeue/agents/xq" -C "$DIR" recheck "$JOB" --if-block "$TOKEN"
"$HOME/.local/share/xcodequeue/agents/xq" -C "$DIR" status --history-limit 0
```

If a failed job's recheck is refused, leave the checkout untouched and report the block. Do not stop a helper or use queue-wide recovery.

If XQ refuses the recheck of a successful Bazel, Bazelisk or Steve job and the same job is still blocked, collect the read-only report immediately.

```sh
"$HOME/.local/share/xcodequeue/agents/xq" -C "$DIR" doctor --bazel "$JOB" --json
```

Report the job number, test result and redacted JSON. If XQ included a short diagnostic code such as `[bazel:command_exit]` in the recheck refusal, include that code separately. It describes the original attempt. The later observation may differ. Keep full stderr, ordinary status, logs, tokens and local paths private. Only use `--probe-idle` when the user explicitly asks for a live server check.

A report never authorizes release. If the command is unavailable, the token is missing or the target changed, report the block and stop.

### If the original Bazel server later exits

Do not poll for exit or repeat the initial recheck. On a later check of your own `tool_activity_unverified` job, proceed only if the first recheck was refused while the server was live and there has been no follow-up. If the attempt history is unclear, stop. Set `BASE` to the original absolute output base from the build configuration. Never guess it or start Bazel to find it.

```sh
"$HOME/.local/share/xcodequeue/agents/xq" -C "$DIR" doctor --bazel "$JOB" --bazel-output-base "$BASE" --json
"$HOME/.local/share/xcodequeue/agents/xq" -C "$DIR" status "$JOB" --json
```

Require `observation=no_live_candidates`, `output_base=retired_records_match`, `launch_matches=true` and `bazel_client_recorded=true`. Confirm the same source, commit, command, successful exit and unchanged `job.recheck_token` from the first attempt. If any evidence is missing or changed, stop. Otherwise ask XQ to verify the retired server once.

```sh
"$HOME/.local/share/xcodequeue/agents/xq" -C "$DIR" recheck "$JOB" --if-block "$TOKEN" --bazel-output-base "$BASE"
"$HOME/.local/share/xcodequeue/agents/xq" -C "$DIR" status --history-limit 0
```

If refused, report the block and stop. After success, check for already queued work before submitting anything else.

Never infer that a slot is free from log output, an elapsed timeout or a missing client process. Do not retry the build directly, stop a daemon, or fall back to `recover`. Leave registration, queue controls, queue-wide recovery and cleanup to the user unless explicitly requested.
