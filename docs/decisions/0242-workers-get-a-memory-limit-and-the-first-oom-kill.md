# 0242 - Workers get a memory limit and the first OOM kill

Date: 2026-12-23
Status: Accepted. Amended by [0243](0243-workers-get-no-swap.md).

## Problem

On 2026-12-23 between 03:09 and 03:17 UTC the machine `research` (16 cores, 15 GB) ran out of memory. A worker ran the tests of a Rust workspace at the default parallelism: 16 test binaries of about 1.4 GB each. The kernel killed 8 processes, the five-minute load reached 287, journald timed out, and the gateway and the machine were unreachable for minutes. The daemon restarted at 03:18:57 with leftover test processes of the worker still in its cgroup. The daemon unit has `KillMode=process`, so a restart leaves workers where they are.

Decision [0210](0210-the-gateway-runs-first-workers-last.md) ranks workers below the gateway for CPU and disk. It does nothing about memory. Decision [0239](0239-worker-process-cleanup.md) kills a worker's descendants when it ends, but it keeps the tree in memory only, and a process that left the tree before a daemon restart was lost.

## Decision

On Linux with a systemd user manager:

1. **A slice with a memory limit.** `app-agentnetworkers.slice` (the slice of 0210) becomes a user unit file with `CPUWeight=1`, `IOWeight=1`, `MemoryHigh` at 50% and `MemoryMax` at 60% of the physical memory. The numbers are computed from `MemTotal` and written as absolute `M` values, so they do not depend on a systemd that reads percentages, and the owner sees them. Setup writes the file with the daemon service. The daemon writes it at its start when it is missing, for a machine set up by an older version, and never replaces an existing file. Uninstall deletes it.
2. **The first OOM kill goes to a worker.** Every worker process gets `oom_score_adj` 500, written by the daemon right after the start. A user manager can raise a score but cannot lower it below 0, so the gateway is not given a negative score. The work is raised above it. The write needs no systemd, so it also holds on a machine where the scope cannot be made.
3. **One scope per worker.** After the start the daemon moves the worker's process into `agent-net-worker-<id>.scope` in the slice. It uses the call to systemd that 0210 already used (`StartTransientUnit` with `PIDs`), now with a name that is a function of the worker ID, `CollectMode` `inactive-or-failed` and a 10 second stop timeout. When the worker ends, after the tree kill of 0239, the daemon runs `systemctl --user stop --no-block` on the scope. That kills every process in it, also those that escaped the tree, and the scope is not in the daemon's cgroup, so a daemon restart does not own or lose it.
4. **No scope, no failure.** Where the init is not systemd, or systemd refuses, the worker runs where it started and the daemon logs `worker.scope_unavailable` once per start. macOS is unchanged.

## Why these numbers

- `MemoryMax` at 60% leaves 40% for the gateway, the daemon, journald, the owner's sessions and the page cache. On the 15 GB machine that is 9 GB for all workers together, so 6 of the 16 binaries above would have been running when the kill came, and the kernel would have chosen inside the slice.
- `MemoryHigh` at 50% starts reclaim and slowdown before the kill. It makes a memory-hungry suite slow first, and kills only when it still grows.
- Both are shares of the physical memory and not of what is free: the limit must hold when the machine is busy.

## Why workers get the OOM score, not the gateway

An unprivileged user manager cannot set `OOMScoreAdjust=` below 0, and a service cannot lower its own score. Raising the workers' score has the same effect on the ranking and needs no privilege.

## Why not `systemd-run --scope` as a wrapper

It would remove the short window between the start and the move, but a Claude worker is started by Claude's background service, so the daemon cannot wrap it. The move works for every harness with one code path, and what the worker starts after the move is born in the scope. A scope is also not a place for exec properties such as `OOMScoreAdjust=`, which is why the score is written to the process.

## Not done

- No `CARGO_BUILD_JOBS` or `RUST_TEST_THREADS` default. Decision [0211](0211-worker-folders-are-generic.md) says agent-net knows no language or build tool, and the memory limit protects the machine whatever the tool. An owner who wants fewer jobs sets them in `workers.env`.
- No change to admission (`workers.memory_reserve` and the others).
- No `systemd-oomd` or `ManagedOOM` settings: they need the system manager.
