# 0207 - Ending a merger ends its session

**Status:** Built

## What the owner saw

The CTO ran `merger_stop`. It said ok. The merger session stayed online, kept testing a change in its merge worktree, and a new merger on another machine worked the same queue. Two mergers on one queue can merge one change twice.

## Why

`merger_stop` only cleared the project's merger role at the gateway. The role is a record. The merger is a running session with its own test suite, and neither knew the role was gone. A suite started through `agent-net test-run` runs in its own process group, so stopping the session alone would not end it either.

## What we do

- `merger_stop` and a `merger_start` that replaces a merger share one daemon path, `setMerger`. It reads the current merger, moves or clears the role, then stops the old session through the normal session stop. That stop reaches the machine that runs it, as `session_change` action `stop` does.
- The role moves first. The old merger can no longer claim or report a step while it ends.
- The gateway already gives the old merger's claimed steps back when the role moves or ends. Nothing new there.
- A session stop first signals every `test-run` that the session started, found by the process tree of the daemon's test slot connections. `test-run` turns the signal into the kill of its suite's process group and frees the slot. This holds for any session, not only a merger.
- If the old session will not stop, the role change stands. `merger_stop` answers with the session to stop. A start that replaced a merger still succeeds and logs it.

## Not done

The owner's own `merger_set` operation and the CLI `merger set` and `merger clear` still only move the role. They are the owner's direct tools for registering an existing session.
