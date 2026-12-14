# 0223 - Stop shared Codex threads through Codex

Date: 2026-12-14

A thread of the shared Codex app server has no process of its own. Looking for
its terminal process can fail, and signalling the server would end other
sessions. Closing agent-net's subscription also leaves another viewer's thread
running. Busy threads used to take this failing process path even when the
daemon held their subscription.

Stop a discovered shared thread with `thread/archive`. Codex shuts down that
thread and its spawned subtree, and keeps their conversations in its archive.
Leave unrelated threads and the shared server running. Release agent-net's
retained connection only after Codex accepts the archive. A rejected archive
leaves the session and its stop marks unchanged. The stop result says that the
conversation is archived in Codex.

When an explicit background resume reports that the conversation is archived,
call `thread/unarchive`, then resume the same native ID. This also preserves
stop's undo. Ordinary resumes still make one resume request. No enter or herdr
path changes, permission changes or server process signals are needed.

For presence, a loaded-list entry alone is not live. Codex can keep an entry
after its runtime shuts down and report `status.type = "notLoaded"`. Discovery
and reconnect adoption share the same live-peer check. This prevents a stale
online row and prevents adoption from reviving the ended thread. Keep adopting
live CLI and IDE sources as in decision 0221: a background resume can keep its
original source.

The fake uses Codex's WebSocket JSON-RPC methods and notifications. It covers
idle and busy stops, refusal without a stop mark, other-thread survival,
shutdown presence and archived resume. The UI proof uses the existing renderer
at 80x24 and 120x34. Real CLI verification runs after merge in an unsandboxed
session, using only temporary homes and a local fake model.

Codex's [archive implementation](https://github.com/openai/codex/blob/ef5c0178b76343c8727a907f4ea56066b95fc2a7/codex-rs/app-server/src/request_processors/thread_processor.rs#L1988)
ends the runtime before keeping the history. Its
[resume check](https://github.com/openai/codex/blob/ef5c0178b76343c8727a907f4ea56066b95fc2a7/codex-rs/app-server/src/request_processors/thread_processor.rs#L5393)
requires archived history to be restored first.
