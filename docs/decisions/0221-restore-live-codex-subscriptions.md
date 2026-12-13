# 0221 - Restore live Codex subscriptions

Date: 2026-12-14

The daemon keeps a background Codex thread subscribed until the owner stops it.
A daemon restart closes that connection. The next daemon used to discover the
thread without subscribing. Codex then unloaded it after its idle delay and the
session went offline.

At startup adoption and whenever discovery reconnects to the shared app server,
retain the live top-level threads again. Use the loaded list, never history.
Ignore scratch threads, sub-agents, workers and sessions the owner stopped.
Keep one connection per thread, so stopping one cannot drop the others.

This also covers terminal and IDE threads whose mode is unknown. The mode does
not say whether a thread needs a subscriber. An open viewer can disconnect
without ending the owner's session. An explicit stop is kept in the existing
owner-stop table across daemon restarts. An explicit start or resume lifts it.

Discovery remains read-only. Separate retained connections resume the loaded
threads without changing their policy or starting a turn. Their approval
handler sends no response, leaving approvals for the owner's window. This
supersedes the no-subscription lifetime rule in decision 0012 for startup and
reconnect adoption. It does not load old threads from history.

The isolated real-CLI regression uses a local fake model. After restarting the
daemon, it waits for an unsubscribed control thread to unload, then checks that
the target thread is loaded and online. Before the fix, both were gone at that
checkpoint. No paid model or owner session is used.
