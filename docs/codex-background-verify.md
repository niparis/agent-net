# Background Codex verification

The CTO observed the background thread's MCP child exit after task_complete.
A new resume brought it back. This worker did not start a real app-server.
The real app-server check is deferred to the release verify owner on the Mac.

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

## Approval routing

At the same Codex commit, `thread_lifecycle.rs` lines 611-618 takes the thread's
subscriber IDs. In `codex-rs/app-server/src/outgoing_message.rs`,
`ThreadScopedOutgoingMessageSender::send_request` (line 241) passes those IDs
to `OutgoingMessageSender::send_request_to_connections` (line 506).
Ordinary requests go to that set. `notify_client_response` (line 715) and
`notify_client_error` (line 745) use `take_connection_callback` (line 809),
which removes the shared callback. The first accepted result or error wins.
An unanswered connection does not block another subscriber's answer.

There are two exceptions. Human-command approvals are sent only to eligible
human-approval connections. User-verification elicitations select one eligible
owner. `take_connection_callback` rejects replies from other connections for
those requests. Silence from the retention connection cannot consume the
owner's callback. With no owner available, an ordinary approval stays pending.
Source: https://github.com/openai/codex/blob/ef5c0178b76343c8727a907f4ea56066b95fc2a7/codex-rs/app-server/src/outgoing_message.rs#L506

`request_processors/initialize_processor.rs`,
`InitializeRequestProcessor::initialize` (lines 95-103 and 146-154), enables
verification only for the embedded `codex-tui` or the local `Codex Desktop`
host. agent-net identifies itself as `agent-net` and does not request the
`requiredHumanApproval` capability. Its retained socket is eligible for neither
special route, so silence cannot strand a request assigned solely to it.
Source: https://github.com/openai/codex/blob/ef5c0178b76343c8727a907f4ea56066b95fc2a7/codex-rs/app-server/src/request_processors/initialize_processor.rs#L95

## Reproducible regression

Run `scripts/verify-codex-background.sh`. It prints the build commit and runs
named tests against the production resume path through its RPC seam.
The fake server unloads a thread after a turn when the resume client has closed.
With the old `defer rpc.close()` restored, the reachability test fails with
`thread unloaded and its MCP child exited`. With retention it accepts the
next message after the turn. The stop test uses `sessionStopLocal` and checks
that the subscription is released without a second resume. The worker test
checks that owner stop leaves worker lifetime control to the worker path.
The lifecycle tests use no listener, model call, timer or owner setup.
The approval test uses a localhost fake WebSocket server. It sends an approval
followed by a notification. After processing that notification, the client
sends a barrier request. The server counts replies received before the barrier.
Expect zero approval replies, including errors. This proves silence through
ordered protocol state, without a sleep or a short absence timeout.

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
4. Approve: attach to the kept background test session through herdr with
   `codex resume --remote unix:// <test-thread-id>`. In a throwaway thread whose
   existing policy requires approval, ask it to run a harmless command that
   needs that approval. Keep the retained subscription connected. Capture the
   prompt, approve the command as the owner, and wait for the completed turn.
   Expect the owner to see the prompt and the command to complete. Check the
   protocol log for no result or error from agent-net's retained connection,
   including no `-32601`. Do not weaken the owner's sandbox or approval policy.
5. Stop: stop the idle test session through agent-net. Capture the listing.
   Expect its subscription released and no automatic resume. Send no wake
   requests after this step. Clean up only the throwaway session.
6. Worker: in a separate temporary repository, run the existing worker verify
   scenario. Expect its normal completion and shutdown, without an owner
   subscription.

Record errors for every step, including an explicit 'none' when no error appears.
Capture 80x24 and 120x34 frames if reviewing the TUI. No TUI rendering changed.
Real-program frames are deferred to release verify. This worker must not start
a real app-server or access the owner's running server.
