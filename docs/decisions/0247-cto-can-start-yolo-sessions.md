# 0247 - The CTO can start agy or Claude sessions with yolo

Date: 2026-12-24
Status: Accepted. Replaces the "Main sessions never get it" line of
[0049](0049-antigravity-harness.md) and the blanket worker rule in the
Permissions section of [security.md](../security.md).

## Problem

The owner asked the CTO to start an agy or Claude session "in yolo mode": the
harness's own permission skip, with no prompt. agent-net never passed it for an
owner session. agy owner starts got only a one-run allow list, and Claude had no
skip flag. The owner asked for this widening himself and said it must not be a
default; only the CTO's session tools ask for it.

## Decision

- **One field, only on the CTO's tool.** `session_change` action
  `session_start`, `resume` or `restart` takes an optional `yolo` boolean. No
  setting, default or TUI control turns it on, and no worker tool offers it.
- **What it passes.** For an agy or Claude owner session, `yolo: true` adds the
  harness's own `--dangerously-skip-permissions` to that launch: agy approves
  every tool, and Claude Code stops its permission prompts for that session.
- **Kept on the session.** The daemon keeps an empty marker,
  `yolo/<harness>-<conversation id>` in its state directory. A later automatic
  resume, including the MCP repair and a resume after a daemon restart, passes
  the skip again.
- **How it ends.** A CTO restart without `yolo` removes the marker and launches
  without the skip. A plain resume without `yolo` leaves it as it is.
- **Workers are unchanged.** Worker starts never pass the skip. Their own
  sandbox and permission rules are the same as before.
- **Other harnesses.** Codex already resumes with
  `--dangerously-bypass-approvals-and-sandbox`, so a Codex start accepts `yolo`
  and ignores it. Pi and OpenCode have no skip to add, so a `yolo` start of
  either is refused with one line.

## Consequences

- The CTO can open a session that never asks before a tool or a shell command.
  Only the owner's request should lead to it.
- The marker is one more small file in the daemon state directory. A stale one
  outside those above is harmless: no launch reads it without that conversation.
- The owner's own session form does not show the field, and a local
  `session_start` or `session_resume` that sets it without the CTO's actor is
  refused. Only the CTO's advertised tool offers it; it is not a setting and
  not a default.
