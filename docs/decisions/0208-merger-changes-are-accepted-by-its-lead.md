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
- With no live project lead, the merger may name a reviewer, as in 0155. It may
  not name itself or a session of its own agent. So the step never waits for
  nobody.
- With no parent in the tree, or only the CTO, nobody holds the step. The stuck
  notice goes to the merger.

There is no new role, setting or stored field. The gateway reads the parent from
the tree each time it checks, and only when a merger's accept or review is open.

## Not done

The hand-back notice that the merger reads still says that the caller owns
accept. The merger brief is rewritten in a later change.
