# Background Codex verification

The CTO observed the background thread's MCP child exit after task_complete.
A new resume brought it back. This worker did not start a real app-server.
The sandbox blocks listeners. The release verify owner must check the Mac.

## Source evidence

Inspected openai/codex commit ef5c0178b76343c8727a907f4ea56066b95fc2a7.
In `codex-rs/app-server/src/request_processors/thread_lifecycle.rs`,
`UnloadingState::unloading_target` (lines 75-90) returns no unload target
for an owned subscription. An inactive unsubscribed thread has an unload target.
`unload_thread_without_subscribers` (line 920) removes the thread state and
calls `thread.shutdown_and_wait()` (line 941).
Source: https://github.com/openai/codex/blob/ef5c0178b76343c8727a907f4ea56066b95fc2a7/codex-rs/app-server/src/request_processors/thread_lifecycle.rs#L920

This supports idle unload as the cause, but does not establish the exact
version or unload delay of the owner's binary. agent-net previously closed
the resume connection after registration. Discovery does not subscribe.
The fix keeps the resume connection open. It adds no poll, read or timer.
Workers continue using their private app-server connection.

## Reproducible socket-free regression

Run `scripts/verify-codex-background.sh`. It prints the build commit and runs
named tests against the production resume path through its RPC seam.
The fake server unloads a thread after a turn when the resume client has closed.
With the old `defer rpc.close()` restored, the reachability test fails with
`thread unloaded and its MCP child exited`. With retention it accepts the
next message after the turn. The stop test uses `sessionStopLocal` and checks
that the subscription is released without a second resume. The worker test
checks that owner stop leaves worker lifetime control to the worker path.
No listener, model call, timer or owner setup is used.

## Release verify on the Mac

Use only a new throwaway permanent session in a temporary repository.
Do not use an existing owner thread. Record `agent-net version`, `codex --version`
and the released agent-net commit as the build line. Use a fixed 120x34 terminal,
UTF-8 locale and the same temporary repository for each run.

1. Open: create the test session, then resume it in the background through
   agent-net. Capture the session listing and process tree as text.
   Expect the session online and an MCP child below the shared app-server.
2. Type: send a harmless message to that test session. Wait for its completed
   turn event. Capture the listing and process tree again. Expect the session
   online and its MCP child still present after the server's idle unload delay.
   Use process and thread events to establish state, not a fixed sleep.
3. Message: send another harmless message through agent-net. Wait for its
   acknowledgement. Capture the listing and reply. Expect the same native
   thread to receive it without a manual resume.
4. Stop: stop the idle test session through agent-net. Capture the listing.
   Expect its subscription released and no automatic resume. Send no wake
   requests after this step. Clean up only the throwaway session.
5. Worker: in a separate temporary repository, run the existing worker verify
   scenario. Expect its normal completion and shutdown, without an owner
   subscription.

Record errors for every step, including an explicit 'none' when no error appears.
Capture 80x24 and 120x34 frames if reviewing the TUI. No TUI rendering changed.
Real-program frames are deferred to release verify because this worker cannot
start a listener and is forbidden from accessing the owner's running server.
