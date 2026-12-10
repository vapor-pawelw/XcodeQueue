// Package process supervises queued build commands on macOS (XQ-04). It
// implements ports.Process and ports.Logs.
//
// # Launch
//
// Start runs argv directly, without a shell, in ProcessSpec.Directory. A
// relative executable containing a slash resolves against that directory and
// a bare name resolves through the worker's PATH. The child becomes the leader
// of a new session and process group, reads stdin from /dev/null and writes
// stdout and stderr to one pipe, so the log interleaves both streams in
// arrival order.
//
// The build environment is an allowlist taken from the worker environment:
// DefaultEnvNames, LC_* and Options.ExtraEnvNames. NSUnbufferedIO=YES is
// added so Foundation tools flush output promptly, and JobEnvVar (XQ_JOB_ID)
// carries the job ID. Environment values are never written to state or to
// supervisor log notes. Child output itself can still contain secrets.
//
// # Launch handshake
//
// The runner journals launch intent, calls Start and journals
// Handle.Identity() as soon as Start returns. Start creates the job log
// exclusively before launching, so:
//
//   - No log means no child was launched for the job.
//   - Start returning an error without a handle means the launch failed and
//     nothing is running (Activity is stopped).
//   - A handle returned with an error is still supervised and is being
//     stopped. Wait reports the outcome.
//
// After an interruption before identity was saved, Inspect(nil, spec) scans
// the user's processes started after the log was created for the job marker
// in their exec environment, which the kernel exposes unchanged.
//
// # Identity
//
// ProcessIdentity.StartID is the kernel start time as "seconds.microseconds".
// The supervisor does not reap the leader until supervision ends. The zombie
// keeps the PID, which is also the group and session ID, reserved, so group
// signals can never reach a process that reused the number. XNU does not
// reuse a PID that is still a live group or session ID, so a different
// process holding the leader PID proves the identified group has ended.
//
// # Stopping
//
// RequestStop and Spec.RunTimeout (measured from launch) race to set the stop
// reason. The supervisor then closes Stopping and sends SIGINT, SIGTERM and
// SIGKILL to every process group in the child's session, waiting
// GracePeriod, TermPeriod and KillPeriod for the session and group to empty.
// After a natural leader exit, leftover members are stopped the same way
// without a stop reason. The exit code is kept whenever the leader exited
// normally, including a successful exit after SIGINT.
//
// # Uncertain termination
//
// The result is ActivityUnverified when members survive SIGKILL, when
// processes carrying the job marker remain outside the session, when process
// state cannot be read, or when a daemon tool was involved and the job was
// stopped or killed by a signal. Daemon tools (DefaultDaemonTools: bazel,
// bazelisk, steve) are matched on argv[0] and by sampling group members
// while the job runs. A natural exit of such a client means its server
// finished the command. Otherwise only a configured ToolCheck that reports
// stopped clears the result. Inspect applies the same rules for recovery.
//
// # Logs
//
// Output is written to <StateDir>/logs/<JobID>.log (directory 0700, file
// 0600). When the current segment reaches half of Options.LogLimit it becomes
// <JobID>.log.1, replacing the older segment, so disk use stays within the
// limit and the most recent output survives. Supervisor messages are prefixed
// with "[xq] ". Tail returns whole trailing lines within a byte limit.
// LastOutputAt advances only when child bytes arrive.
package process
