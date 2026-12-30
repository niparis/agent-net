# 0250 - A live session of the caller's agent stands in for a gone caller

Date: 2026-12-30
Status: Accepted. Extends [0148](0148-caller-steps-belong-to-the-callers-agent.md), which gave a caller's delivery steps to any live session of the caller's Agent, to ended workers.

## Problem

A worker ends with `owner_gone` when its caller stays offline past the grace (`workers.caller_gone_grace`, 10 minutes). The check looked only at the caller's own session. So a live session of the same Agent could not continue the worker or start it again, and the worker ended anyway.

After `session_change replace` moved the caller to a new session on another machine, the machine that held the worker still judged the old caller. It refused a continue that the gateway had already accepted.

## Decision

- **One rule, at the gateway.** `internal/sessions/worker_caller.go` decides who stands for a worker's caller: `WorkerCallerStands` for a continue or a message that starts the worker again, and `WorkerCallerLive` for the `owner_gone` check. It uses the live-session check of [0148](0148-caller-steps-belong-to-the-callers-agent.md) (`dbdelivery.AgentLiveSession`) and follows replacements (`LiveSession`).
- **The caller holds the role.** The caller stands for its worker. A session that replaced the caller holds the role, and the replaced session does not stand.
- **Online first.** While the caller is online, only the caller stands. A second session of the same Agent is refused.
- **A stand-in while the caller is gone.** While the caller is offline, any live session of its Agent stands. A worker, owner, bot or CTO session does not count. A session of another Agent does not stand.
- **An unknown caller** stands only for itself.
- **The clock.** A worker ends with `owner_gone` only when nothing stands for its caller for the grace. The grace does not change.
- **The machine asks.** The daemon asks the gateway (`query.worker_caller`) instead of judging alone: for the `owner_gone` check, for a continue (`continueRecord`), for a restart (`resumeWorkerSession`), and for a message to an ended worker in `onDeliver`. No daemon lock is held across the call. A continue or restart that needs a stand-in is refused when the gateway cannot answer. The `owner_gone` check falls back to the caller's own session state when the gateway does not know the question, as before.
- **The stand-in takes one worker.** A session that stands in and continues or restarts a worker becomes that worker's caller. Only that worker moves: its gateway record (`MoveWorkerCallerOf`) and the machine's own record. Other workers of the old caller keep their caller, and so do their hand-back messages. Only a replace moves those.

## Consequences

- A worker is not ended while a live session of its Agent is there to continue it.
- A stand-in can continue or restart a worker, and the new worker and its hand-back belong to the stand-in.
- A machine that never heard of a replace can still continue the worker, because it asks the gateway.
- A change to who may act for a caller is one change in `internal/sessions/worker_caller.go`.
