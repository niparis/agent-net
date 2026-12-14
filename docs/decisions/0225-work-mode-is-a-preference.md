# 0225 - Work mode is a preference, and agy gets its charter

Date: 2026-12-14
Status: Built. The owner asked for it through the CTO on 2026-12-14. Amends 0098.

## Context

Decision 0098 described `workers_code` as "agent-net workers write all code".
The line a session read said the same, with "no owner ask needed". Codex read
it as a ban and refused every edit. The owner wants a default, not a rule.

agy never got its charter. Its MCP process starts with no session, so its start
instructions hold only the global level (decision 0106). agy's hooks returned no
charter text, so an agy session never saw the work mode of its repo.

## Decision

1. The line is a preference, and it is the same in every harness:
   `Work mode (repo forge): prefer workers for code. Write it yourself if your
   lead or owner asks or it is plainly better.`
2. agy gets its charter the way the Claude Code hook gives it (decision 0014
   and the charter block in `charter_send.go`). Its PreInvocation hook sends
   the full charter on the first turn, then again only when it changes, with
   the change notice before the new text. The notes line follows the same rule.
   Workers get nothing from this hook.
3. A send is recorded only after the hook's reply is written. A reply that
   never reached agy leaves the charter due on the next turn.
4. The daemon reads the charter through the cached policy answer. The gateway
   is not called under the agy adapter lock, and the charter read is bounded to
   one second.

## Consequences

- An agy session's first turn carries its charter, which can be a few lines.
  Later turns carry nothing until the charter changes.
- The tests show that the hook sends the charter once and resends a change, and
  that turns inside the cache window do not read the gateway again. They do not
  show that the agy model follows the charter. That needs a real agy run.
- A session with no project node gets no work mode line. Its global-level text
  has the rules only. This is not changed here.
