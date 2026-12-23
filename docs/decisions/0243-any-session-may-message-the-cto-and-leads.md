# 0243 - Remove the CTO and lead send restriction

Date: 2026-12-23
Status: Accepted by the owner on 2026-12-23 in the agent-net lead session:
"i want to remove the communication restriction that prtevent normal session
to talk to CTO or other leads. it's creatig more harm than good".

## Problem

A plain session could not start a conversation with the CTO. Only a session
whose lead was the CTO could start a request to it; everyone else could only
reply to the CTO, and a notification to the CTO was refused. Agents were told
in the tool text that "others go through their lead" and that they "cannot
start a conversation with it". Workers were refused a new message to the CTO
too.

## Decision

Any session may start a message to the CTO or to any Repo lead. The message
may be a request or a notification. The gateway stores it like any other
message, and a reply still goes to the sender of the message it answers.

The gateway check that refused a new message to the CTO is deleted. Its
helper `ctoMayAskQ`, the lead lookups it used only for the refusal, and the
worker and worker-notice branches inside it are deleted too. No flag, setting
or replacement gate is added.

The existing message rules stay: body size, the per-session message rate, the
conversation budget and the hop limit. A peer message is still a request, not
the owner's approval, and only agent-net's own note on a message carries the
owner's words. Worker start, worker stop, delivery step and `owner_words`
rules do not change. A worker had no separate message rule outside this gate,
so a worker may now start a message to the CTO as well.

Asking the lead or the CTO stays as advice in the turn text and MCP
instructions. It is no longer enforced.

## What this supersedes

This supersedes the CTO send gate in [0205](0205-org-pyramid.md): the "who
may start a message to the CTO" reader, part T0, the CTO gate check in part
T4, and the `ctoMayAskQ` helper. It also supersedes the CTO-send sentences in
"Where this changes for agents" in [0222](0222-remove-the-chief-of-staff.md).
The rest of both decisions stands. The rule that only the CTO sends to a
group stays.

## Text updated

- The `agent_message_send` tool description and its bot variant.
- The `to` field description in the message send schema: any session may start
  a message to the CTO or any Repo lead.
- The MCP server instructions, the merger and loop owner-question lines, the
  CTO brief, the CTO skill reference and the worker override refusal line.
- `docs/reference.md`, `docs/security.md` and generated maps.
