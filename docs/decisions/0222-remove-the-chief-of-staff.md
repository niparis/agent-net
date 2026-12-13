# 0222 - Remove the chief of staff

Date: 2026-12-14

The owner asked to remove the chief of staff system. Whatever went to the chief
goes to the CTO.

This replaces decisions [0114](0114-chief-of-staff.md) and
[0201](0201-chief-default-charter.md). It also replaces the parts of
[0171](0171-session-harness-switch.md), [0196](0196-remove-the-desk.md),
[0203](0203-composable-role-sessions.md) and [0205](0205-org-pyramid.md) that
name the chief.

The runtime and the text ship together: no guidance, tool description, brief or
plugin message names the chief.

## What is gone

- The `chief` role, its session start and its loop.
- `chief.get`, `chief.set`, `chief_get` and `chief_set`.
- The settings `chief.model` and `chief.brief_time`.
- The role address `chief`. It is an ordinary session name now.
- The chief's default charter and its place in the Sessions tree.
- The generic "ensure a role session and pin it" loop of 0203. Only the chief
  used it. The CTO keeps its `roleSpec` and the shared launch engine.

Migration 276 deletes the gateway's chief pin and the two settings. It deletes
no session and no Agent. The old chief session is an ordinary session.

## Where messages go now

Held messages, `@owner` delivery steps, merge approvals, folder trust asks and
the redirect reminder go to the session in `cto_session`. Failure notices go to
the project's online lead first, then to the CTO.

A message about a session is a request from that session, so the CTO can answer
it. It is a notification from `agent-net` when no session needs the answer, or
when that session is the CTO. The gateway stores these messages itself, so they
do not count against the session's CTO request rate. With no CTO registered,
the gateway logs `cto.no_cto`.

## What this changes for agents

Owner questions go to the CTO. A session asks its lead. A session whose lead is
the CTO sends the CTO a request. The CTO's start text says that leads bring it
the owner's questions. Messages the TUI kept from the chief stay grouped under
its old names.
