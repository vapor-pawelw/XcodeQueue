# XQ-34 · Search jobs and captured output

The sidebar and output pane search the current window's loaded data. Neither
search changes the queue, starts a command or saves a search history. The
[CLI contract](contract.md) and [job references](22-job-presentation.md) stay
unchanged.

## Find a job

Type a job ID, title, command argument, branch or commit in **Search jobs**.
Words can match different fields. Matching ignores case and diacritics. A
numbered reference such as `job-1` is exact, so it cannot open `job-10`. A
sequence such as `#7` can locate an older job with an opaque ID. Copy and
queue actions always use the ID returned by the CLI.

The filter beside the field shows failed, cancelled and timed-out jobs.
Active builds remain visible, including both slots of a busy pool. Return
opens the first match, skipping unrelated active builds. Filtering leaves
the current detail, diagnostics and log open until another job is selected.
**Clear Filters** restores the list when there are no matches.

## Find in output

Use the magnifying glass in **Captured output** or press Command-F. Find
searches only the loaded tail, **up to the latest 200 lines by default**.
The CLI also applies its byte limit. The pane shows the configured line
limit while Find is open. An empty result says nothing about earlier output.

Search is literal and case-insensitive. Choose **Find Errors** or **Find
Warnings** from the field's magnifying glass to look for `error:` or
`warning:`. These are text shortcuts. They never filter out lines or
replace queue diagnostics. Return or Command-G moves forward. Add Shift to
move backward. Both directions wrap through the same non-overlapping
matches. **Done** or Escape returns focus to the output, where Command-C
copies the selection. **Jump to Latest** resumes following output after
scrolling back.

The app removes complete ANSI styling sequences from displayed text only.
As the tail rolls, Find and manual selections follow the longest surviving
block of lines, including repeated diagnostics. For frequent terms, the
counter shows **1000+ matches**. All matches remain reachable. Find records
their start and end offsets in two bits per UTF-16 unit of displayed text.

## Verification

From `gui`, run `swift test --filter 'JobSearchTests|LogSearchTests'`. The
fixtures cover active builders, hidden selection, legacy references, rolling
output, Unicode ranges, dense tails, wrapping and empty results.

For a native check, use a temporary home, a throwaway bundle identifier and
a private fixture CLI. Resize to 860 × 540 and check both appearances.

- Set `job-search` and toggle `job-filter-unsuccessful`. Check the selected
  detail during refresh. Try a missing reference, then `job-search-clear`.
- Press `log-find`, set `log-find-field` and inspect `log-find-scope`,
  `log-find-result` and the selected text in `job-output-text`. Exercise
  `log-find-previous`, `log-find-next` and `log-find-done`.
- Scroll `job-output` while the tail grows, then press `jump-to-latest`.
  Confirm that stale output warnings and job diagnostics remain visible.
