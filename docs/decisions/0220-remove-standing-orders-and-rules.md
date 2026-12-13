# 0220 - Remove standing orders and rules

Date: 2026-12-13

Status: Approved by the owner on 2026-12-12 as part of the combined removal plan ("combined plan approved"). This is slice 2. Slice 1 removed owner judgments.

## Context

The owner's standing orders and rules each now live in a charter or in the merger brief. The CTO checked all 42 live rows. What was left was dead plumbing: the `cto_standing_orders` tool, the `standing.search`, `standing.history` and `standing.update` frames, the standing orders block in the CTO start text, and the rows.

The `standing_orders` table also holds the gateway notes ([decision 0158](0158-gateway-notes-v1.md)) and the answer rows. Those stay.

## Decision

- Delete the `cto_standing_orders` tool, its catalog entry and its CTO class entry.
- Delete the standing orders block from the CTO start text and from the Claude CTO prompt hook. The hook now makes one gateway read fewer each turn.
- Delete the order list, the add form and the `standing.search`, `standing.history` and `standing.update` frames. The notes section of Settings keeps list, delete and undo.
- Migration 272 deletes the rows of kind `order` and `rule`, and their copies in `standing_order_history`. It names no row id.
- Keep the table, its full text index, its history table and every other kind of row.

## Consequences

- An order the owner gives the CTO is saved in a charter, not in the gateway.
- Old CTO conversations that hold a standing orders block in their first message show it in the timeline, because the block heading is no longer known to `StripStartBlock`.
- Removing the last handover pointer or note title is no longer announced to a running Claude CTO, because the start block can now be empty. It reads the current block after the next compaction.
