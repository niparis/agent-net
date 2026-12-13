# 0219 - The Graph tab is a list

Date: 2026-12-13
Status: Built on branch agent-net/w_85dc55d6f9f614dc. The owner approved it as Tier 0 item 6 and Tier 3 item 13 of the audit's removal plan. It supersedes decision 0042.

## Context

Decision 0042 drew the Graph tab as a picture. The picture used a kitty pixel renderer when the terminal allowed it, a Braille fallback, pan and zoom, focus levels, mouse navigation and an animation mode. It needed its own scene, camera, frame cache and talk poll. The owner reaches the network through the card, the CTO and Sessions. The picture cost code and tests, and it hid the org order that the card and the CTO rely on.

## Decision

The Graph tab lists the nodes in org pyramid order: the CTO, then each repo lead with its agents, then each repo under its lead. Up and down select a row. Enter opens the card for the selected row. The card sits beside the list on a wide terminal and under it on a narrow one. It keeps the charter, rules, edges and keys. Dormant nodes are hidden until `d` shows them.

The tab draws no picture and has no mouse actions. These are removed: the graphview package, both renderers, pan and zoom keys, focus levels, the animation mode (`AGENT_NET_GRAPH` and `AGENT_NET_GRAPH_MOTION`) and the TUI's talk poll for the picture. The gateway's graph data, its change feed and the other tabs do not change.

## Consequences

- The list shows nodes, not sessions. Sessions stay in the Sessions tab and as live dots on the card.
- The picture's colour cues are gone: gold owner lines, pink traffic lines and the message counts on edges. The card's IN and OUT columns still show every edge and its rule.
- Tests that compared the picture's goldens now compare the list's goldens.
