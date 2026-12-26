# 0249 - Sessions announce themselves; the daemon never searches

Date: 2026-12-26
Status: Accepted. Shared registration path, Antigravity (`agy`), and Claude Code (`claude`) are moved. Other harnesses follow in later slices.

## Problem

When agent-net started an Antigravity session, the daemon tried to discover the new conversation by scanning processes, folders, and local state. In a folder with several sessions, or when a harness changed how it stored conversations, or when a start was slow, the wait timed out with a misleading trust hint even when the session was up and running `agent-net mcp --antigravity`.

## Decision

- **One shared path.** Launched sessions already receive `AGENT_NET_SESSION` (and `AGENT_NET_START_ID` for agy starts). When `agent-net mcp` connects to the daemon over the local socket, it sends `start_ref` in `hello`, preferring `AGENT_NET_START_ID` over `AGENT_NET_SESSION`.
- **Native conversation ID when exposed.** When the harness gives the MCP process its conversation ID (for agy, `antigravity.google/root_conversation_id` on `tools/call`) or a hook reports it (`conversationId` with `startRef`), the daemon binds that exact conversation to the waiting start.
- **No daemon search.** The daemon waits for that registration instead of scanning processes, folders, or conversation history.
- **Antigravity moved first.** `internal/daemon/agy_discover.go`, its `agy_starts` lookup table, and the resume process scan (`agyByConversation` / `seedResumedAgy`) are deleted. On a resume, the daemon already knows the conversation ID, so `start_ref` in MCP `hello` registers the resumed process as idle. On a start, if MCP connects without a conversation ID, the daemon records the MCP peer's agy ancestor PID so a hook from that exact process still claims the start even if its hook env lost `AGENT_NET_START_ID`.
- **Accurate timeout errors.** The misleading folder-trust hint is removed from the agy start timeout. The error states whether MCP connected without a conversation ID or never registered at all.
- **Claude Code moved.** Owner starts, resumes, wakes, workers, and the CTO launch with `AGENT_NET_SESSION` or `AGENT_NET_START_ID` and register `start_ref` in `d.claudeStarts` before running `claude --bg`. `launchClaudeBackground` waits for `agent-net mcp`, `cto-mcp`, or a Claude hook carrying that `start_ref` and session ID, instead of scanning `ClaudeSessionsDir` or transcripts. `findClaudeBg`, `findClaudeSessionFile`, and `claudeResumeSettled` are deleted. `typed_prompts.go` matches unfinished marks by Claude's 8-character job ID prefix instead of scanning session files. Each MCP hello and hook carrying `start_ref` (or `SessionStart`) logs one line with `start_ref`, `session`, and `claimed` or `skipped` with the reason. A CTO start's `start_ref` only authorizes `cto-mcp`, and an ordinary start's `start_ref` cannot authorize `cto-mcp`. The Claude adapter still polls session files for inbox sockets, status, and manually started sessions.
- **Other harnesses follow later.** Codex, OpenCode, and Pi start discovery stay unchanged until their own slices.

## Gap

Antigravity 1.6.4 does not expose its conversation ID to `agent-net mcp --antigravity` via environment variable or MCP `initialize`. It exposes `antigravity.google/root_conversation_id` only on `tools/call`, and `conversationId` on hooks. A start without a hook therefore still waits until the first MCP tool call or hook reports the ID. No search fallback is added.

## Consequences

- Starts and resumes bind by start ID instead of guessing across a shared folder.
- A daemon restart does not rediscover an agy process that sends no hook and has no saved `agy_main_sessions` row.
- `session_change` action `trust` (and `folder_trust`) also writes `~/.gemini/antigravity-cli/settings.json` `trustedWorkspaces` when `~/.gemini` exists, leaving all other keys untouched.
