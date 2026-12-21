# 0239 - Stop worker descendants and sweep recorded worktree orphans

Date: 2026-12-21
Status: Proposed for the project lead to accept.

## Problem

Stopping a worker's process group misses test runners and their children when they create their own process groups. Once the harness exits, those children can be reparented to init, so their old parent chain is lost. Orphans can also survive an earlier daemon or worker end.

## Decision

Before stopping a worker's harness, take a snapshot of its descendants. Signal each captured process directly, even if it is in another group. Check its start token before each signal. Send SIGTERM first, then SIGKILL after the worker's normal grace period. The existing harness group stop remains in place.

On the hourly worker cache cleanup, inspect orphan processes against the daemon's recorded ended worktrees. A candidate must belong to the daemon's user, have init as its parent, and have started no later than the recorded worker end. Its working folder must be in that worker's worktree, or in a worker temp folder with the worker's ID still in its environment. The end must be at least an hour old. Process owner and refusal checks and live session and worker checks protect active work. Resolve folder symlinks when they can be read. Recheck the record, process identity, folder and Claude roster before each signal. Log each outcome with the pid, command and worker.

## Limits

A process that escapes before the tree snapshot can be found only if its working folder, environment and a retained worktree end record identify it. A shared temp folder or a session's old project folder alone does not identify which ended session created a process. The sweep leaves those processes alone. A process that changes its folder, exits or is replaced while the sweep runs is skipped when a recheck detects it.
