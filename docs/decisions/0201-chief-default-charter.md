# 0201 - The chief of staff has a default charter

Superseded for this setting by [decision 0228](0228-remove-work-mode.md).

Date: 2026-11-28
Status: Built. The owner asked for it in the chief's chat on 2026-11-28, and the agent-net lead passed it to a worker.

## Context

The chief of staff's charter was written by hand. A new or reset chief had no charter, so each one needed the owner's words typed in again. Three other things were wrong at the same time:

- A session's per-turn text showed the global work mode line (`workers write all code`) even when its Agent was set to `on_request`. The session's own Agent level was not applied to its node text.
- The global rules still named `agent_permission_propose`. Decision [0198](0198-cut-dues-learning-findings-and-permission-proposals.md) removed that tool.
- The chief's charter did not follow decision [0196](0196-remove-the-desk.md): requests arrive as messages, and an item only the owner can decide goes to him in the chief's chat as one line with a recommendation.

## Decision

1. **A default charter for the chief.** Naming a session as chief writes the default into its Agent's charter, in each field that has no value. The fields are `accepts`, `refuses`, `escalate` and `work mode` (`on_request`). The text is in `internal/gateway/chief_charter_default.go`. A value the owner or the CTO set stays. The gateway also fills the current chief once, when it upgrades.
2. **The Agent's work mode reaches the per-turn text.** The text of a session now shows the work mode its Agent resolves to, not the one of its node alone. An Agent-level `on_request` hides a global `workers_code` line. Only the work mode moves; the other charter text of the node is unchanged.
3. **The stale rule goes.** A migration takes the sentence that names `agent_permission_propose` out of every stored charter value. It keeps the other items of each value and records the change in the graph history. Nothing in the code writes the sentence again.

## What this does not do

- The agent level does not take `purpose`, so the default has none. The purpose of a team is set on the team.
- A chief whose session has no Agent gets nothing. There is no charter to hold the default.
- Naming the chief again fills any field the owner cleared. The default fills empty fields each time a session is named, as a reset does.
