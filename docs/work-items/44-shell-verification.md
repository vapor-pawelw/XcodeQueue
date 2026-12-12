# XQ-44 · Verify the Terminal command in new shells

Only an explicit install, restore or retry starts zsh or bash. After setup,
every supported shell mode must exit successfully and report the installed
`xq` through a complete, per-probe marker. The [shared runner](33-gui-performance.md)
starts these checks with the system PATH, without adding the app's fallback
directories. Each stream has a 64 KiB limit. The timeout covers both shell
exit and pipe closure in either order. Each mode has 9 seconds to answer,
leaving a second for timer scheduling and termination. ZDOTDIR lookup has
5 seconds. A late reply cannot count as success. Timeout signals apply only
to the launched shell.

A failed, incomplete, oversized or timed-out check leaves the installed
command in place and reports that PATH could not be verified. **Try Again**
in setup or **Retry PATH Check** in Settings checks configured files without
rewriting them. A failed ZDOTDIR lookup leaves the startup files alone and
offers **Retry Terminal Setup**. A confirmed competing command remains a
conflict. These states do not trigger the main window's restore banner.

Settings and setup keep the action shown at confirmation. If the command,
its ownership record or a required PATH block disappears before a retry,
the check stops without starting a shell or writing files. Review the
updated action before confirming any repair.

Inspection and preview only read the files and ownership record. A change to
the shell, command or startup files invalidates the saved result. Old records
still establish ownership, but cannot prove a successful check.

Run `swift test --package-path gui --jobs 2 --filter 'TerminalCommandTests|SetupFlowTests'`.
The tests use disposable homes and cover an early `exit 12`, missing replies,
closed pipes before a stalled exit, retries, and startup file protection.
