# 0244 - Workers may not swap

Date: 2026-12-23
Status: Accepted. Amends decision 0242.

## Problem

Decision [0242](0242-workers-get-a-memory-limit-and-the-first-oom-kill.md) gave
`app-agentnetworkers.slice` `MemoryHigh` at 50% and `MemoryMax` at 60% of the
physical memory. On 2026-12-23 around 09:30 UTC, the machine `research` (15 GB
RAM, 8 GB swap) hosted the gateway and about 10 `rustc` processes held 8.8 GB
of memory, right at the 9.1 GB cap. The slice was not OOM-killed. It swapped.
5.8 GB of swap was in use, 190 MB of memory was free, memory pressure was 62%
full and IO pressure was 80% full with 86% IO wait. The gateway and every
interactive session on the machine became unbearably slow, and the gateway link
dropped.

With cgroup v2, `MemoryMax` limits RAM only. Swap use is separate, through
`MemorySwapMax`, which defaults to unlimited. `MemoryHigh` throttles and
reclaims memory above the high mark, which pushes pages to swap. The cap was
meant to make a runaway worker die, not to push the whole machine into swap.

## Decision

1. **No swap.** The slice unit sets `MemorySwapMax=0`. At `MemoryMax` the
   kernel OOM-kills inside the slice, where workers have `oom_score_adj` 500,
   and the gateway's disk stays free.
2. **No `MemoryHigh`.** Drop the `MemoryHigh` line. With no swap it only adds
   reclaim stalls before `MemoryMax` and has no concrete benefit. The 60%
   `MemoryMax`, the OOM score, the worker scopes and worker placement are
   unchanged.
3. **A marked slice that the owner can still own.** The unit starts with a
   marker line naming agent-net, the unit version and a checksum of the rest.
   Setup and a daemon start rewrite the file when agent-net wrote it and nobody
   edited it, and the content differs from the current unit. A file with no
   valid marker, a marker version newer than the binary, or content that does
   not match the checksum is left alone. The exact unit that decision 0242
   shipped, which has no marker, is recognized for a machine with the same
   memory so existing machines pick up the swap limit. After a rewrite, systemd
   is reloaded with `systemctl --user daemon-reload`.

## Why no swap

At the 9.1 GB cap the slice could still grow into 8 GB of swap. The kernel
preferred reclaiming to killing, and the resulting swap traffic stalled the
gateway and the owner's sessions on the same machine. Without swap the cap is
a real wall: the memory controller has nowhere to move the pages, so the
out-of-memory killer acts inside the slice.

## Not done

- No change to the 60% figure, the OOM score, worker scopes or worker placement.
- No `MemoryHigh` or other early slowdown setting.
