# 0226 - The Codex CTO is a thread of the shared app server; OpenCode no longer runs the CTO

Date: 2026-12-14
Status: Built. The owner asked for it through the CTO. Amends 0157 and 0203.

## Context

The owner: "The only difference between CTO and other sessions should be the CTO
restricted MCP. Anything else should either die or become a CTO restricted
MCP." The CTO had its own OpenCode server and its own Codex app server, each
with its own start, delivery, restart and view code.

## Decision

1. The CTO runs on Claude Code or Codex. The default is Claude Code. A stored
   OpenCode harness moves to the first usable harness of the model list, else to
   Claude Code, with no error. OpenCode stays for workers, mergers and the
   owner's sessions.
2. On Codex the CTO is one thread of the owner's shared app server, started,
   delivered to and viewed like any other thread. Its thread config holds the
   CTO MCP server.
3. `agent-net cto-mcp --codex` is that server. The shared app server is the
   parent of every thread's MCP process, so the daemon admits a call only for
   the CTO's active thread, which Codex names in `params._meta.threadId`.
4. The CTO's Codex skill is a project skill of its folder. The shared server's
   extra skill roots are for the whole server, so agent-net does not set them.

## Consequences

- A daemon stop leaves the Codex CTO's thread loaded. There is nothing to
  restart at the next start.
- The CTO's thread is reachable through the shared server's control socket, as
  every thread of the same operating-system user is. The private server's
  token no longer guards it.
