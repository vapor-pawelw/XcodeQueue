# XQ-45 · Job input and agent handoff

For the existing [status contract](contract.md), both `xq status --json` and
`xq status JOB --json` expose optional fields on each job. Schema versions,
job references and stored requests stay unchanged.

| Field | Meaning |
| --- | --- |
| `source_mode` | `snapshot` for jobs submitted with `--snapshot`, as recorded at admission. Ordinary submissions omit it. |
| `working_dir` | Slash-separated directory relative to the submitting worktree (`source_path`). The root is omitted. |
| `isolated` | The existing `true` flag records the submitter's declaration that the job can overlap safely. It does not prove that jobs overlapped. |

Plain status and wait identify a **snapshot commit** and show a non-root
working directory. In the app, **Snapshot** appears beside the short commit
and in the row's accessibility label. Expand **Job Details** to see the
reported input, working directory and isolation. Older CLIs may omit markers.
The app leaves missing information out, so an unmarked job carries no claim
about HEAD, isolation or the directory where it ran.

## Copy for Agent

Open a job row's context menu and choose **Copy for Agent**. The app copies
plain text locally using the displayed job. It runs no command and sends
nothing. The copy button, **Copy job-N** and Command-C still copy only the
exact CLI reference, including an opaque reference from an older CLI.

The summary includes that reference, submitting worktree, full commit and
phase or outcome. It adds the selected repository path when different, the
reported input and directory, isolation when known, and any exit code,
including zero. Paths can disclose local folder names. Controls and line
separators are escaped so each field stays on one line. The summary excludes
the command and title, environment, request ID, diagnostics and logs.

## Checks

The Go status tests cover both envelopes, plain status and wait, and the
unchanged contract fixtures. Swift presentation tests check the exact copied
text. With `XQ_BIN` set, `RealXQReferenceTests` also exercises an isolated
snapshot from a nested directory in a linked worktree. Set `XQ_OLD_BIN`
to a build from `3c5475f` to exercise opaque references.
