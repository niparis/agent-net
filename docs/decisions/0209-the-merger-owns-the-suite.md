# 0209 - The merger owns the suite

**Status:** Accepted. Amends [0063](0063-merger-session.md) and completes the
"Not done" part of [0208](0208-merger-changes-are-accepted-by-its-lead.md).

## Context

The merger's first message was about 600 words of procedure. It never said
that the merger owns the default branch's tests or the speed of the suite, and
it told the merger to report a test failure back to the caller. A broken test
on the default branch was therefore handed back to a lead whose change did not
cause it.

The owner's words on 2026-12-12: "it HIS JOB to fix the broken tests, it HIS JOB
to make the test suite faster", and "do NOT stack more tules on top of more
rules".

## Decision

The merger owns three things:

- getting ready changes tested and merged, fast and safe;
- the health of the default branch's tests, so a broken or flaky test is fixed
  by the merger through a worker and a normal reviewed change;
- the speed of the suite, also through a worker and a normal reviewed change.

A change's own failing test still goes back to that change's author. The
merger does not write features to make a test pass.

The charter states this ownership and the safety lines. Procedure
that the model can work out from the step contracts and the tools is not in the
brief. The safety lines are: push only a tested tip; never force-push, retag or
delete tags; never use the owner's checkout or another session's worktree;
never commit build outputs, binaries or secrets; report steps with hashes read
from git; ask the chief of staff for an owner decision.

The test step contracts say the same. A failure in the change fails the step;
a broken or flaky test on the default branch that the change did not cause is
the merger's work, not a failure handed to the caller. The worker notice no
longer tells the reader that it owns accept, because a merger's change is
accepted by its lead (0208).

The merger brief now travels in the session charter for both merger roles and
repo merger pins. The existing charter hash sends an updated brief once to a
live merger, and the compaction hook restores it. The first message points to
the charter so startup does not repeat the brief. Only the daemon's
`merger_start` action sends that first message. Assigning a hand-started
session as merger does not send it, and restarting the daemon does not replay
it. The charter covers those sessions too.

## Not done

No new step, gate, limit or tool. The merger remains bound by the project's
normal review and merge rules for its own changes (0208).
