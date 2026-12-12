# XQ-51 · Choose the source when a project hook blocks a command

Choose the source before submitting the equivalent argv from the command's
working directory.

- `xq run -- PROGRAM ARG...` pins local `HEAD`. It excludes uncommitted edits.
- `xq run --snapshot -- PROGRAM ARG...` captures the current files on disk
  for paths in Git's index, including unstaged edits. Submit from a task
  checkout separate from every registered builder.

If the snapshot needs a specific untracked file, review it first. Put
`--include PATH` before `--` for that file. Use a literal path relative
to the worktree root, even from a subdirectory. Ignored files stay out.

The [classifier](../../internal/classifier/README.md) gives both choices
on every block without inspecting edits, echoing arguments or submitting a
job. The adapters relay this message through the existing version 1 protocol.

## Verification

```sh
go test -p 2 -count=1 ./internal/classifier ./integrations/claude ./integrations/opencode
python3 -B integrations/codex/test_adapter.py
go test -p 2 -count=1 ./tests/e2e -run '^TestInstallerAndHooks$'
```

The installed hooks exercise the built CLI in a temporary home. They relay
both source choices, pass already queued commands and leave the queue empty.
