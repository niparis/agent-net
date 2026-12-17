# 0235 - Remove the Graph tab

Date: 2026-12-16
Status: Built on branch agent-net/w_36a3fad57f79d8fa. The owner said "yeah delete the graph TUI". It supersedes decision 0219.

## Context

Decision 0219 turned the Graph tab into a list. The list still cost a screen, an
agent card, a node find, a charter form, a lead picker, card-only actions
(autonomy, standing loop, project name, hide project) and 47 golden files. The
owner reaches the network through Sessions, the CTO, the CLI and MCP. The tab
was a second place for the same data and a second set of keys to keep.

## Decision

The TUI has four tabs: `1` Sessions, `2` Quotas, `3` Messages and `4` Settings.
`c` still opens the CTO from every tab. The Graph tab, the agent card, the
Graph find, the charter form, the lead picker, the map view and the
card-only actions are removed, with their keys, help sections and goldens.

The org, charter, graph and delivery backend does not change. `agent-net graph`,
`agent_graph_read`, `graph_get`, `graph_view`, `charter_set`, `node_settings_set`
and `project_change` keep working. What the card showed is read there.

## Consequences

- `cto_ui_show` with `tab: graph` no longer switches a screen. The request is
  accepted and the notice still shows; readers use `agent_graph_read`.
- A hidden project node stays hidden in the stored preference, but the TUI no
  longer offers a way to hide or show one. Sessions still hide and show.
- A project display name and a node's autonomy or loop are still set through
  the operator methods and the CTO; the TUI no longer has a form for them.
- The TUI-only `graph_view` backend read is no longer called by any screen. A
  later slice removed it: the daemon operator, the `query.graph` gateway frame
  and their org code are gone. `graph.get` and `agent_graph_read` stay.
