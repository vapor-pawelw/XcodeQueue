# XQ-47 · Large queue histories in the GUI

The GUI starts with `xq status --json`. A successful response that fits the
[XQ-33 capture limits](33-gui-performance.md) still shows every job. The
16 MiB status stdout limit and 4 MiB stderr and log limits are unchanged.

## Reading a large queue

If a successful queue report was truncated, the GUI requests
`xq status --json --history-limit 100`. If that response is also truncated,
it tries `--history-limit 0` once. Each attempt is a fresh read. The GUI
decodes only a complete response and uses that one snapshot for the builder,
edit safety, active jobs, queued jobs and history. Single-job status, logs
and controls never receive a history limit.

The XQ-43 CLI keeps all active and queued jobs in admission order. It also
keeps the most recently admitted completed jobs up to the requested count.
The sidebar shows the CLI's `omitted_history` count whenever it is positive,
even when the list is empty. To see the complete history, run `xq status`
from the repository in Terminal. For one earlier job, use its original
reference with `xq status JOB --json` or `xq logs JOB --tail 200`.

After truncation, automatic polls start with the smaller request, even if
the previous limited call failed. Each poll fetches current status. Use
**Refresh Queue** (Command-R) to try full history again. Changing settings,
reopening the app or receiving a report with no omissions also resets the
next request to full history. The GUI keeps the limit in memory and leaves
the stored queue untouched.

## Failure behavior

Timeouts, nonzero exits, malformed responses, unsupported schemas and
inconsistent active jobs in a limited report end the read. If an older CLI
rejects the flag, the GUI shows its diagnostic and suggests choosing a
compatible xq in Settings. If the active and queued jobs alone exceed the
limit, the GUI reports that explicitly. A previous snapshot stays visible
with edit clearance withdrawn until a successful refresh. A settings change
discards late results and their history limits.

## Verification

```sh
swift test --jobs 3 --package-path gui --filter 'LargeHistoryTests|ClientReliabilityTests|QueueRefreshTests'
```

In a disposable Git repository with a temporary HOME, the Swift model used
a CLI built from `git archive 7928715`. For 10,000 completed jobs with 2,400-byte
arguments, the full JSON was 28,607,971 bytes. The 100-job report was
286,308 bytes with 9,900 omissions. Repeated polls used just the shorter
request, and `xq status job-1 --json` still returned the omitted job.

Additional fixtures covered a running and a queued job alongside those
10,000 completions, 100 large completions requiring the zero limit with and
without live jobs, an oversized active job, a small queue and the pre-XQ-43
CLI at `c4ca932`. Two schema v2 pool fixtures kept both active jobs and both
queued jobs at limits of 100 and 0, including when slot order differed from
admission order. The state file checksum stayed unchanged in every case.
These checks exercised the model and CLI without launching the app.
