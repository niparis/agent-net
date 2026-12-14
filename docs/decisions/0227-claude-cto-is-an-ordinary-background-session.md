# 0227 - The Claude CTO is an ordinary background session

Date: 2026-12-14
Status: Built. The owner asked for it through the CTO. Amends 0171 and 0203.

## Context

The owner: "The only difference between CTO and other sessions should be the CTO
restricted MCP. Anything else should either die or become a CTO restricted
MCP." The Claude CTO had its own job engine: its own start, adoption, crash
monitor, inbox frames, transcript reader and delivery restart.

## Decision

1. The CTO's Claude is a `claude --bg` session started like any other, in
   `<state>/cto/claude` under the name `agent-net-cto`.
2. The Claude adapter discovers it, delivers to it and reads its transcript.
   The daemon keeps only its conversation, job and process IDs.
3. It stays out of the network session list. Its folder and name mark it.
4. `cto-mcp` admits a process at or below the process whose Claude session file
   says: background job, the CTO's name and folder, and not stopped. While the
   daemon tracks a running CTO job, no other session file can take its place.
5. The private crash monitor and the Claude delivery restart are gone.

## Consequences

- A job that ends is noticed by discovery. The next message or Enter starts a
  new job on the same conversation.
- A message that the CTO's inbox accepts and Claude never takes is not sent
  again. The other harnesses keep their delivery check.
- The CTO timeline shows what the transcript of any session shows, including
  tool calls and the message frame around each text.
- The peer check no longer holds a process start token taken at launch. It
  reads the session file that Claude Code writes, which a same-user process
  could also write. The tracked process still wins while it runs.
