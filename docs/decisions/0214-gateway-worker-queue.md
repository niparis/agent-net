# 0214 - Worker starts wait at the gateway

Date: 2026-12-13

Supersedes the queue of [0018](0018-admit-workers-by-machine-load.md), and its
point that a start on a machine with no report skips the wait. Admission rules,
worker costs and machine scoring stay as 0018 and later decisions describe them.

## Why

The owner wants starts to use the available machine when a project is registered
on several machines. A wait in one daemon cannot move to another machine. Two
queues (gateway and daemon) would have to agree on order, cancel and expiry.

## Decision

The gateway keeps the only queue, in `gateway.db`, in arrival order. A daemon
has no queue. When it cannot take a launch, a continue or a restart, it answers
`no_room` and the gateway keeps the wait.

- A start waits when no machine that can run it has a fresh load report with
  room. Every daemon reports as soon as it connects, then every 10 seconds, with
  or without a sampler. It also reports at once when a failed start or an ended
  worker frees room.
- `agent_worker_start` answers `queued #N` with a `q_...` ID and no machine. A
  waiting start goes through placement and the model picker again when it may
  run. A continue and a restart stay on the machine that holds the worker.
- A row that cannot run waits while the drain tries the next one. Earlier rows
  keep priority on the machines that could run them.
- Several machines can take a start at once. One machine takes one waiting
  start until it has answered.
- The queue is looked at when a start joins it, a machine connects, a load
  report says there is room, a worker ends, a wait is cancelled, and on the
  minute maintenance tick.
- A wait ends with a `status: not started` notice after
  `workers.queue_timeout`, when its owner stays offline for
  `workers.caller_gone_grace`, or when its stored row cannot be read.
- `agent_worker_stop` and `agent-net stop` cancel a wait by its ID. A stop of a
  worker drops its waiting restart or move to another model.
- A start whose model the machine cannot run goes back into the queue with what
  it asked, when the gateway chose the model.
- The daemon that has no room keeps the ended worker's worktree, and the
  worktree of a base branch, for `workers.queue_timeout`.
- `query.usage` carries the waiting starts for `agent-net workers` and the TUI.

No gateway or daemon lock is held while calling the other side or the database.
An atomic count of waiting rows keeps an empty queue from reading the database.

## What is left out

- The `queue_timeout` key of `node.json` is gone. Use the
  `workers.queue_timeout` setting.
- At the upgrade, a start still in a daemon's old queue is reported as not
  started. Its caller starts it again.
- The queued answer and the list give the reason "waiting for a machine with
  room", not one machine's load figure. `agent-net workers` prints each
  machine's room above the list.
- Gateway first, workers last (decision 0210). An older daemon under a newer
  gateway can still queue a restart itself.
