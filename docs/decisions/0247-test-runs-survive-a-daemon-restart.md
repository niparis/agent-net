# 0247 - Test runs survive a daemon restart

Date: 2026-12-24
Status: Accepted. Extends W18 in [0002](0002-workers.md).

## Problem

The daemon restarts for an upgrade, several times an hour. The CTO's friction
review said a merger's test run was lost at such a restart, and the merger
started it again from scratch.

Workers are not the cause. W18 already keeps them: the daemon unit has
`KillMode=process`, the plist has `AbandonProcessGroup`, a worker has its own
session and its own systemd scope, and the next daemon adopts the running
workers (`TestWorkersSurviveADaemonRestart`).

The test run is the gap. The suite is a child of `agent-net test-run`, not of the
daemon, so it keeps running. But `test-run` held one local connection to the
daemon, and the slot lived on that connection. When the daemon restarted:

- A suite in the queue got a connection error and `test-run` exited. The merger
  saw a failed command and ran it again.
- A suite that ran lost its slot. The new daemon saw no holder, so another
  suite was admitted next to it.
- The finished run could not be recorded: the call failed and the gateway got
  no record of it.

## Decision

- `test-run` and `run-slot` dial the daemon again when the connection breaks.
  They try every second for up to five minutes. A request in the queue is sent
  again.
- A running suite asks the new daemon for its slot back with `resume`. The
  daemon holds the slot for that connection with the core count the suite had,
  if no other suite holds it. It does not queue the request: the suite already
  runs. If another suite got the slot first, the answer is no, and the running
  suite keeps going without a slot.
- The record of a finished run is sent on the new connection.
- No change to the unit, the plist or the worker code. No new setting or limit.

## Not done

- A run is not recorded when the new daemon does not know the calling session
  yet. That is the existing `not recorded: no session` answer.
- No attempt to order a resume against the queue after a restart. At most one
  suite ran before the restart, so at most one resume comes, and an admitted
  waiter that wins the race only runs next to it for that suite's remaining
  time. This is what happened on every restart before.
