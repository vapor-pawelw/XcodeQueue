// Package runner implements the per-repository background worker and builder
// lease (XQ-09). It implements ports.Worker for the CLI and exposes Serve, the
// entry point of the detached worker process.
//
// # Worker lifetime
//
// At most one worker serves a repository. It holds an exclusive flock(2) on
// <StateDir>/worker.lock for as long as it owns the queue. The kernel drops the
// lock when the worker dies, and the descriptor is close-on-exec, so a build
// child never inherits it. Holding the lock also grants exclusive recovery
// ownership: an active lease found by a lock holder was left by a dead worker.
//
// Activation and idle exit use one rule: whoever releases the worker lock
// re-reads the queue after releasing it and either takes the lock again or
// activates a new worker if dispatchable work exists. Activate returns at once
// when it observes the lock held, because the holder's post-release check
// happens after the caller's durable admission. Otherwise it spawns a detached
// worker (Spawner) and waits until the lock is held or the child exits cleanly.
// A starting worker retries the lock briefly so a concurrent probe cannot turn
// it away; a worker that cannot obtain the lock exits successfully.
//
// A worker lingers for Options.IdleTimeout with an empty, healthy and unpaused
// queue. It exits at once when the queue is paused or blocked, except that it
// stays while queued jobs have a wait timeout to expire. While dispatch is
// enabled and the head job is waiting for a busy builder, it rechecks every
// Options.RecheckInterval.
//
// # Builder lease
//
// A claimed job holds the store's active lease through preflight, checkout,
// LFS materialization, child execution and restoration. Before each builder
// mutation the runner durably journals its intent: the saved checkout and
// staging intent before Stage, launch intent before Start and the process
// identity as soon as Start returns. Process quiescence is journaled only when
// the process owner verified it.
//
// Preflight failures leave the builder untouched, so the job is requeued with
// its original sequence and a diagnostic describing what blocks it. Every
// later failure goes through restoration. Restoration uses a fresh context and
// runs only when the child is verified stopped. The lease is released as safe
// only after a verified restore; otherwise the builder is blocked and the job's
// source ref stays pinned. Refs are released after finalization.
// The worker polls queued wait deadlines every Options.PollInterval while
// the lease is held, including during restoration.
//
// # Cancellation
//
// Cancellation is a persisted request in the store (xq cancel, xq pause
// --abort). The worker polls the store every Options.CancelPollInterval while
// a job is active. Before staging, the store's Requeue finalizes a cancelled
// job. After staging the runner stops asset checks or the child, restores the
// checkout and finalizes; the store records the cancelled outcome.
//
// # Recovery
//
// A worker starting with an orphaned active lease recovers it from journal
// evidence. With no builder mutation recorded the job is requeued. Otherwise
// recorded or possibly launched processes are inspected first, the checkout
// is restored only after the process is verified stopped, and the job is
// finalized as failed. If either check is inconclusive the builder is blocked
// with the lease evidence. No signal is ever sent to a recovered process.
//
// Recover (xq recover) repeats these checks for a blocked builder under the
// worker lock and clears the block only after process termination and the
// checkout are verified. A maintenance lease whose owner is verified gone is
// released only after the builder checkout passes preflight at its HEAD.
package runner
