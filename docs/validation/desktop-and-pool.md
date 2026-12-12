# macOS queue and desktop checks

These December 12, 2026 checks used disposable repositories on Apple silicon
with macOS 27 beta, Xcode 27.3 (27C5035i), Go 1.26.4 and Git LFS 3.8.1.
The app targets macOS 14. Runtime checks covered the installed beta only.

## Can two builds overlap?

The [parallel Xcode fixture](parallel-xcode.md) ran twelve builds of a small
Objective-C project at `fa3f1e8`. Each pair used two snapshots with distinct
local edits and an explicitly included file. Both jobs were queued before the
timer started. Wall time runs from resume through the final wait, including
checkout, LFS, both builds and restoration.

| Pair | One builder | Two builders | Time both commands ran together |
| --- | ---: | ---: | ---: |
| First, fresh outputs | 6.129 s | 3.412 s | 1.309 s |
| Second | 5.238 s | 3.442 s | 1.406 s |
| Third | 5.025 s | 3.229 s | 1.252 s |

Median wall time fell from 5.238 to 3.412 seconds. The pool used separate
output directories. After all pairs, the original checkouts, local edits and
LFS object were intact. Changing an output invalidated the cleanup preview.
A fresh confirmation removed the two fixture outputs and preserved history.

Only use `--isolated` for jobs that can safely share a machine. In particular,
give each slot its own build products and avoid running two jobs against the
same simulator. Hardware, shared services, cache warmth and project size all
affect throughput. [Measure a representative build](lfs-benchmark.md) before
choosing a default for your project.

## Large responses

One failure fixture referenced a missing local LFS object from 20,866 paths.
The worker refused to launch the build. The new response showed 16 records
and pointed to a private, mode-0600 report containing all 20,866 paths and
object IDs.

| Measured bytes | Before (`01c8095`) | With bounded diagnostics |
| --- | ---: | ---: |
| Output from `xq wait` | 4,985,404 | 4,576 |
| Output from `xq status --json` | 6,655,065 | 6,362 |
| Queue state file | 8,283,400 | 7,954 |

The state file measurement excludes the separate report. This test measures
the cost of reporting a failure. The [LFS benchmark](lfs-benchmark.md)
measures discovery, materialization and restoration on successful builds.

In another fixture, 10,000 completed jobs produced 29,508,191 bytes of status
JSON. The desktop client retried with `--history-limit 100`, decoded 295,528
bytes and reported 9,900 omitted jobs. The history stayed on disk. A manual
refresh tries the full history again.

## Regression checks

At `27b87f2`, [the check script](../../scripts/check.sh) passed with
`--race`, including the Go end-to-end suite, agent adapters and 307 Swift
tests. The 307 Swift tests also passed in Release. The native window tests
covered setup with a moved app and cancellation with the current CLI and
two older generations. The [GUI guide](../../gui/README.md) explains how
to run these checks and when macOS Accessibility access is needed.

Two earlier concurrent submission runs encountered a crash in Apple Git
2.54.0 (Apple Git-157) from the beta toolchain. The queue reported the Git
failure. The final race suite passed, as did five focused reruns using
Apple Git 2.50.1. The cause of the Git crashes remains unknown.

The [target Mac fixture](target-mac-fixture.py) also exercised Xcode
cancellation and a successful follow-up build. For Bazel 7.6.1 and a stand-in
Steve wrapper, cancellation left the builder blocked when daemon activity
could not be verified. An operator must check those tools before recovery.
The fixture does not establish how a production Steve installation behaves.
