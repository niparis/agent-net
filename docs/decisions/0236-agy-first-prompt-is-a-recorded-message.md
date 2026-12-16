# 0236 - the first prompt of agy is a recorded message

Date: 2026-12-16

Status: Built

## What the owner saw

A new agy session got its first message from the CTO. The text said to reply
with `agent_message_send`. The CTO takes replies only, so the send was refused.

## Context

agy creates its conversation with its first prompt, so agent-net passes the
first message as the `-i` prompt. That text was not an agent-net message, so it
had no ID to reply to. The gateway stores a message only for a session that
exists, and the session exists only after agy has started.

## Decision

1. **The writer's daemon picks the message ID** before agy starts, and the
   prompt names it: "Reply with agent_message_reply to message <id>".
2. **The message is stored once the session exists**, from the writer, under
   that ID, as delivered. The gateway never pushes it, so the session reads the
   text once.
3. **It uses its own frame**, `msg.record_prompt`. An older gateway refuses it
   and does not deliver the text a second time. A reply then fails, as before.
4. **A relayed start** carries the ID in the start request. The machine with
   the writer stores the message when the other machine reports the session.

The owner's own words go into the prompt unchanged and are not recorded.
