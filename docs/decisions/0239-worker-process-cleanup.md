# 0239 - Stop worker descendants and sweep recorded worktree orphans

Date: 2026-12-21
Status: Accepted.

## Problem

Stopping a worker's process group misses test runners and their children when they create their own process groups. Once the harness exits, those children can be reparented to init, so their old parent chain is lost. Orphans can also survive an earlier daemon or worker end.

## Decision

Each worker check shares one process-table snapshot and remembers live descendants of the workers it checks. This preserves their identities if a harness exits and the operating system reparents them before the daemon notices. As soon as a worker starts to end, take another snapshot before waiting for state writes or harness statistics, and combine it with the remembered processes. Signal each captured process directly, even if it is in another group. Check its start token before each signal. Send SIGTERM first, then SIGKILL after the worker's normal grace period. The existing harness group stop remains in place.

On the hourly worker cache cleanup, inspect orphan processes against the daemon's recorded ended worktrees. A candidate must belong to the daemon's user, have init as its parent, and have started no later than the recorded worker end. Its working folder must be in that worker's worktree, or in a worker temp folder with the worker's ID still in its environment. The end must be at least an hour old. Process owner and refusal checks and live session and worker checks protect active work. Resolve folder symlinks when they can be read. Recheck the record, process identity, folder and Claude roster before each signal. Log each outcome with the pid, command and worker.

Sessions started by the daemon also pass an `AGENT_NET_SESSION` marker to commands. The marker is a launch ID, or the known session ID on wake, since a new gateway session ID arrives after launch; OpenCode uses its native session ID with an `opencode:` prefix. The daemon persists the marker's link to the gateway session and records its end. An exited discovery report counts as an end even if the harness keeps its session file. Claude gets the marker in session settings, Codex in the thread's shell environment policy, and Pi and Antigravity in the pane environment. OpenCode's shared service carries the tool call's session through async context into its shell environment hook. Codex recursively merges the thread config table into the owner's config: other `set` entries and policy fields survive; only a preexisting `AGENT_NET_SESSION` value is replaced. No shared server environment is changed. The hourly sweep applies the same user, orphan, start-time, identity and refusal checks to a marker linked to a session that ended more than an hour ago. It rechecks the end record and live session before each signal. A resumed session clears its end. Unknown and unmarked processes are left alone. This covers only commands started after this change.

## Limits

A process that escapes before any tree snapshot can be found only if its working folder, environment and a retained worktree end record identify it. The live descendant snapshots are kept in memory and are lost on a daemon restart. A shared temp folder or a session's old project folder alone does not identify which ended session created a process. The sweep leaves processes without a known end record and ownership evidence alone. A process that changes its folder, exits or is replaced while the sweep runs is skipped when a recheck detects it.
