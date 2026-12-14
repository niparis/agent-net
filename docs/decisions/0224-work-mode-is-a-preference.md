# 0224 - Work mode is a preference, and agy gets it each turn

Date: 2026-12-14
Status: Built. The owner asked for it through the CTO on 2026-12-14. Amends 0098.

## Context

Decision 0098 described `workers_code` as "agent-net workers write all code".
The line a session reads said the same, with "no owner ask needed". Codex
read it as a ban and refused every edit. The owner wants a default, not a rule.

agy never got the line. Its MCP process starts with no session, so its start
instructions hold only the global level (decision 0106). agy's hooks return no
charter text, so an agy session never saw the work mode of its repo.

## Decision

1. The line is a preference, and it is the same in every harness:
   `Work mode (repo forge): prefer workers for code. Write it yourself if your
   lead or owner asks or it is plainly better.`
2. agy gets the line at the start of each turn. Its PreInvocation hook injects
   it as a `[agent-net]` user message. It does this only for an owner session
   whose mode is `workers_code`. Workers get nothing from this hook.
3. The daemon reads the line from the session's charter text, through the
   cached policy answer (`protocol.WorkModeTextLine`). The gateway is not
   called under the agy adapter lock.

## Consequences

- An agy turn in a `workers_code` repo carries one extra user message, about
  30 tokens. Every other turn carries nothing.
- The tests show that the hook injects the line and that turns inside the
  cache window do not read the gateway again. They do not show that the agy
  model follows the line. That needs a real agy run.
- agy still gets only the global rules at start. Repo rules and the rest of
  the charter do not reach agy turns. That is a separate gap.
- A session with no project node does not get the work mode line. Its
  global-level text has the rules only.
