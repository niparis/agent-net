# 0208 - The merger's lead accepts and reviews the merger's changes

**Status:** Accepted. Amends [0148](0148-caller-steps-belong-to-the-callers-agent.md) and [0155](0155-caller-names-a-reviewer.md).

## Context

The owner wants each project's merger to make its test suite faster by starting
workers. Those changes must go through normal review. Accept and review belong
to the caller, and the merger is the caller of its own workers. It also tests
and merges. So one session would judge, test and merge its own change.

## Decision

For the accept and review steps of a change whose caller is a merger session,
the step owner is the merger's parent in the Sessions tree
([0205](0205-org-pyramid.md)): the lead session of the project.

- The parent stands where the caller stands for those two steps. It gets the
  task, it may report it, and its agent is woken for it as 0148 says.
- The merger may not report either step. The change's caller stays the merger,
  so a failed accept or review goes back to it and it can continue its worker.
- Test, merge and release do not change.
- A merger session is the registered merger of a project, or a session whose
  agent has the merger role.
- The merger names no reviewer for these steps, whether the lead is live or
  not. It must not choose who judges the change it merges. The step waits for
  the lead, and the lead is woken. A step stuck past `delivery.step_stuck`
  follows the usual stuck path.
- With no parent in the tree, or only the CTO, nobody holds the step. The stuck
  notice goes to the chief of staff, or else the CTO, never to the merger. It
  asks for a project lead.
- Delivery steps also wake an offline Antigravity (agy) session, so a lead on
  agy is woken too. agy has no server or background mode, so the wake opens a
  pane in agent-net's herdr, never the owner's ([0154](0154-the-owners-herdr-is-read-only.md)).
  The wake has the checks of a session resume: no second agy on a conversation
  a live one runs. Known limit: an agy opened without `--conversation` and with
  no prompt yet has no record, so it is not seen.
  It needs autonomy `wake` for a ready step, as Codex does. A stuck notice wakes
  it under `wake_on_message`. A plain message does not wake it.

There is no new role, setting or stored field. The gateway reads the parent from
the tree each time it checks, and only when a merger's accept or review is open.

## Not done

The hand-back notice that the merger reads still says that the caller owns
accept. The merger brief is rewritten in a later change.
