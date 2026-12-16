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
// added so Foundation tools flush output promptly. IBToolNeverDeque=1 asks
// ibtool and actool to run without the shared ibtoold pool. Swift Build and
// XCBuild are asked to host their service inside the client. Every surviving
// process still needs verification if a tool ignores these requests.
// JobEnvVar (XQ_JOB_ID) carries the job ID. XQ_BAZEL_OUTPUT_BASE gives
// wrappers a per-builder path for a persistent output base. XQ leaves argv
// and Bazel settings unchanged. Environment values are never written to
// state or supervisor log notes. Child output itself can still contain secrets.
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
// Start also keeps its own durable launch record, <StateDir>/logs/<JobID>.launch,
// so the runner's journal is not the only copy of the identity. The record is
// created after the log and before launch, and an exclusive flock is taken on
// an open file description the child inherits as descriptor 3. flock locks
// belong to the description, so the lock survives the worker. Start writes
// and syncs the identity into the record before it returns and before any
// output is copied, and only then releases the lock.
//
// After an interruption before the runner saved identity, Inspect(nil, spec)
// uses the record's identity. Without one, a held lock proves a live launch.
// Otherwise (the worker died between launch and commit and the child closed
// descriptor 3, or the log predates launch records) Inspect scans processes
// started after the record or log was created, as described below.
//
// # Job process scan
//
// Every child carries JobEnvVar in its exec environment, which the kernel
// exposes unchanged for ordinary binaries. For Apple platform binaries
// (/bin/sh, /bin/sleep, xcodebuild and the tools it runs) the kernel reports
// argv but redacts the environment, so marker absence there proves nothing.
// Such an opaque process counts as possibly belonging to the job unless OS
// evidence rules it out: a member of its session started before the job, its
// parent chain reaches an older process other than launchd, a newer ancestor
// has a readable environment without the marker, or neither it nor a newer
// ancestor works inside the job directory. A job process orphaned to launchd
// still matches through the directory it started in, while launchd agents
// and XPC services (which start in "/") and processes descending from older
// shells and apps do not block jobs.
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
// After a natural leader exit, the supervisor samples the remaining
// members for up to 250 ms before signalling any that are still present.
// Cancellation and timeout skip this grace period. The exit code is kept
// whenever the leader exited normally, including a successful exit after
// SIGINT.
//
// # Uncertain termination
//
// The result is ActivityUnverified when members survive SIGKILL, a marked
// or opaque survivor outside the session cannot be cleared, or process
// state cannot be read. Stopping a daemon client, losing it to a signal or
// having to signal leftover group members also requires a tool verdict.
// Daemon tools (DefaultDaemonTools: bazel, bazelisk, steve) are matched on
// argv[0] and by sampling session and group members while the job runs and
// once more before stopping. Natural exit is determined from the leader's
// status. A wrapper must wait for its tools and propagate interruption.
//
// Each sampled tool is recorded as durable per-job evidence in
// <StateDir>/logs/<JobID>.daemons, replaced atomically and synced before it
// is relied on and never rotated with the log. Failure to record it makes the
// result unverified. Recovery calls Inspect under exclusive worker ownership
// before any external signal. Inspect records live daemon tools it finds, so
// a later inspection does not lose that information if the client exits.
// A wrapped Bazel client that exits between samples can also be recorded
// from its verified server, workspace and startup file for this launch.
// Inspect treats a tool named by argv[0] or by the
// evidence as involved. For interrupted or unknown outcomes it requires
// at least one applicable ToolCheck per tool and a stopped verdict from
// each applicable check. External checks cannot clear a live marked process.
//
// # Completed clients
//
// After a normal client exit, including a nonzero exit, the worker can
// wait up to ten seconds in total for detached helpers to finish. It binds
// macOS NOTE_EXIT watches to the original PID and start time, including
// for Apple tools with an opaque environment. It never signals these
// helpers. A fresh group and job scan must then find no remaining activity
// beyond any servers still requiring verification. The original exit code
// is preserved.
//
// The default macOS supervisor can distinguish an idle Bazel JVM from a
// build after client completion. It verifies the workspace, embedded JVM,
// output base, server records and ownership of the local connection. A
// nonblocking info server_pid command must finish on each original server
// under its command lock. A busy result gets one retry on initial completion
// while the job still holds the checkout. A fresh scan must confirm the same
// processes and server records. An earlier server may retain its first job's
// marker, so the probe also checks JVMs and clients in the builder.
// If an original server and other helpers remain after a normal exit, the
// supervisor pins the server set before waiting for those helpers. It must
// verify the same set again before making the command-lock request.
// Any unidentified survivor prevents clearance. After group cleanup the
// built-in check requires at least one verified idle server. All observed
// servers must predate the leader's exit. A failed command must
// match the original launch and recorded Bazel or Bazelisk client. Only a
// job-specific recheck can verify the original server's retirement. Missing
// command results, cancellations and timeouts cannot use this path.
// Bazel's interruption code and possible shell signal statuses veto the
// daemon check. No exit code confirms that a server is idle. See
// docs/validation/target-mac.md for the tested versions and limitations.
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
