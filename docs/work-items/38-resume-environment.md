# XQ-38 · Resuming an empty queue

When a healthy queue has no work and no worker, `xq resume` leaves worker
startup to the next submission. For example, resuming from a GUI with a
minimal `PATH` and then running `xq run -- myteam-build` from Terminal lets
the new worker find the tool on Terminal's `PATH` and inherit its
`DEVELOPER_DIR`. Completed jobs in history do not require a worker.

## When a worker starts

`resume` clears pause durably, then reads the queue again. This catches a
job admitted while paused whose worker may already have exited. A later
submission arranges its own activation. Pending jobs, maintenance, and an
active, blocked or unverified builder in any slot still trigger activation.
This lets a new worker reconcile an orphaned lease even without a waiting
job. The worker still checks pause and builder safety before claiming work.
Use `xq recover` to resolve a block after addressing its cause.

If a worker stopped after recording a terminal outcome but before releasing
the job's Git ref, the next worker startup retries that cleanup. An empty
`resume` can leave the ref in place until then.

If the state check or activation fails after the pause was cleared,
`resume` reports the failure and leaves that change in place. Check
`xq status` and retry `xq resume` once the problem is resolved.

## Selecting Xcode for a job

The client that starts the worker supplies its environment. A worker can
stay idle for 30 seconds by default. An existing worker keeps its original
environment across submissions and controls. A resume with pending work
can itself start the worker, and concurrent clients can race to start it.
The worker resolves bare program names with its own `PATH` and passes
allowlisted variables, including `PATH` and `DEVELOPER_DIR`, to the child.
Setting `DEVELOPER_DIR` on a later `xq run` client cannot change that worker.

To select Xcode even when a worker is already running, pass the assignment
to `/usr/bin/env` after `--` and use an absolute program path. Adjust the
paths to your installation.

```sh
xq run -- /usr/bin/env DEVELOPER_DIR=/Applications/Xcode.app/Contents/Developer \
  /usr/bin/xcodebuild -version

xq run -- /usr/bin/env 'DEVELOPER_DIR=/Applications/Xcode Beta.app/Contents/Developer' \
  PATH=/opt/myteam/bin:/usr/bin:/bin:/usr/sbin:/sbin \
  /opt/myteam/bin/myteam-build
```

These settings apply to the command and its descendants. Worker operations
such as Git checkout still use the worker's environment. The queue does
not save the client's ambient environment. Explicit assignments in argv
are saved with the job and visible in status, and command output can appear
in logs. Keep credentials out of both.
