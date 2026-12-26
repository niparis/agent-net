# Documentation

[Decision 0036](decisions/0036-primitives.md) defines the network primitives, including agents, sessions, tasks, edges, authority and autonomy.

## Use it

- [quickstart.md](quickstart.md): your first day, step by step: install, meet the CTO, add machines and projects, give work to a lead.
- [tour.md](tour.md): a tour of every TUI screen and what you can do on each.
- [evidence.md](evidence.md): the evidence deep dive: how a change moves through its steps, what each step records, and how that feeds the picker.
- [feature-map.md](feature-map.md): the tabs, panels, keys and agent and CTO tools by the names the owner uses. Generated from the code.
- [principles.md](principles.md): the product principles that decide unclear design choices.
- [data-model/tables.md](data-model/tables.md) and [data-model/tools.md](data-model/tools.md): every gateway table, and the tables each MCP tool reads and writes (a snapshot from 2026-11-22).
- [setup.md](setup.md): install, add a machine, update, remove. The details behind the README quickstart.
- [reference.md](reference.md): ports, files, environment variables, flags, and what setup changes on your machine.
- [gateway-data.md](gateway-data.md): each table in the gateway database: what it holds, who writes and reads it, where it shows, and how long rows are kept.
- [security.md](security.md): the trust model, and what agent-net does not protect against.
- [troubleshooting.md](troubleshooting.md): first checks and fixes for common problems.
- [model-choice.md](model-choice.md): the model-selection deep dive: what agent-net decides for each session start, how it decides, what each start checks, and what you can change.
- [test-speed.md](test-speed.md): what made the slowest tests slow and how each was fixed (2026-11-12).
- [agent-guidance.md](agent-guidance.md): the text agent-net adds to your agents' instruction files.
- [../plugins/pi/README.md](../plugins/pi/README.md): the Pi extension.
- [mcp-registry.md](mcp-registry.md): the shared MCP server registry (tools of one machine's servers, used by agents on all machines).
- [upgrade.md](upgrade.md): how machines upgrade, and what happens to running sessions.
- [opencode.md](opencode.md): OpenCode sessions and the plugin.
- [codex.md](codex.md): Codex threads as peers: how they are found, how messages reach them, setup and limits.
- [antigravity.md](antigravity.md): Antigravity (`agy`): what agent-net does with it so far.

## Work on it

- [../AGENTS.md](../AGENTS.md): build, test, layout and conventions.
- [lessons.md](lessons.md): engineering lessons from the build, one short rule each, with what happened and where to read more.
- [../RELEASING.md](../RELEASING.md): cut a release and update machines.
- [roadmap.md](roadmap.md): work the owner wants that has not started yet.
- [design/start-sessions.md](design/start-sessions.md): owner session starts, built; the record is history.
- [design/tool-redesign.md](design/tool-redesign.md): the agent and CTO tool redesign: contracts, owner decisions and the task list.
- [design/keys-audit.md](design/keys-audit.md): every TUI key, where the meanings collide, and a proposed consistent key map.
- [design/ask-wait-lifecycle.md](design/ask-wait-lifecycle.md): the state chart of an ask and of a session wait, and the two property tests that check it.
- [design/owner-front-door-plan.md](design/owner-front-door-plan.md): design approved 2026-11-12; the chief of staff and ask intake are built: the chief as the owner's front door, and the CTO intake (decisions 0150 to 0152).

## Design history

These files record how the project was planned and built. They are kept for context. They are not kept up to date, and parts of them are out of date (names, ports, plans that changed). For how things work now, use the pages above and the code.

- [archive/](archive/): early briefs, reviews and design proposals, kept for context. The design proposals cover modularity, settings layers, org and team records, TUI options and model capability.
- [archive/brief.md](archive/brief.md): the original brief.
- [archive/review.md](archive/review.md): review of the brief and the build order.
- [decisions/](decisions/): decisions taken, one file each. [0003](decisions/0003-gateway-record-and-inventory.md) covers the gateway log, repo info, harness inventory and retention. [0005](decisions/0005-registered-projects.md) covers registered projects. [0004](decisions/0004-tui-and-event-feed.md) covers the TUI, session mode and model, and the event feed.
- [0192](decisions/0192-remove-desk-in-flight-and-handled.md): the Desk's In flight and Handled for you lists are removed, with the gateway read, the sort-history hiding feature and the data it stored.
- [0177](decisions/0177-owed-replies.md): open requests and orders with no final reply get one automatic reminder nudge to the recipient after an idle duration, then one ask routed to the chief of staff.
- [0178](decisions/0178-gateway-network.md): proposed, not scheduled. A network of gateways: each owner keeps one gateway, gateways link through a separate listener, only messages cross, repos are private, shared or public.
- [0179](decisions/0179-gateway-schema-reduction.md): approved 2026-11-20. Reduce the gateway schema from 155 to 118 tables in 10 parts; the audit in `docs/design/gateway-schema-audit.md` is the evidence. Measured 2026-11-26 with later work: 67 tables.
- [0180](decisions/0180-urgent-messages-reach-a-busy-session.md): accepted 2026-11-21. An urgent message reaches a busy session at its next tool call (Claude Code hook, Pi and OpenCode plugins) or in its running turn (Codex).
- [0183](decisions/0183-worker-tables-rework.md): approved 2026-11-21. Fold nine worker and picker tables into the rows they describe, and remove the delegation policy.
- [0203](decisions/0203-composable-role-sessions.md): approved 2026-11-29, built. CTO and chief of staff declare a composable `roleSpec` that differs only in MCP profile, initial prompt, skills, folder, model list and gateway pin. The chief and the CTO's Claude, Codex and OpenCode runtimes run on the shared engine, and the CTO's harness switch and harness pick use it. The end-to-end checks and dead-code removal are done.
- [0204](decisions/0204-learned-task-needs.md): done 2026-12-01. The browser routing rules are deleted: the picker no longer guesses what a task needs or what a harness can do with a browser, and every harness stays a candidate.
- [0202](decisions/0202-v06-schema-baseline.md): built 2026-11-28. v0.6 makes a new gateway database from one baseline, `schema.sql`, the exact version 261 schema, and refuses a database older than v0.5.185. Superseded for the baseline number by [0232](decisions/0232-v06-schema-baseline-at-280.md).
- [0222](decisions/0222-remove-the-chief-of-staff.md): the chief of staff is removed. What went to it goes to the CTO session. Replaces 0114 and 0201.
- [0226](decisions/0226-codex-cto-on-the-shared-app-server.md): the Codex CTO is a thread of the shared app server, with `agent-net cto-mcp --codex`; OpenCode no longer runs the CTO. Amends 0157 and 0203.
- [0227](decisions/0227-claude-cto-is-an-ordinary-background-session.md): the Claude CTO is an ordinary `claude --bg` session; its private job engine is gone. Amends 0171 and 0203.
- [0214](decisions/0214-gateway-worker-queue.md): worker starts wait in one queue at the gateway; the daemon queue is gone.
- [0215](decisions/0215-owner-words-sources-and-window.md): the owner's words also count from Codex, from the question box and from his messages to any session, for 24 hours.
- [0217](decisions/0217-remove-playbooks-struggle-signals-and-ratings.md): the playbook, the struggle signs, the quality signals and the worker ratings are removed. Migration 265 drops the playbook and ratings tables.
- [0213](decisions/0213-owner-words-count-from-any-session.md): the owner's words count at every gate from any session, and an approval step takes them from any session that is not a worker.
- [0212](decisions/0212-remove-nudge-pauses-and-firing-log.md): the chief of staff nudge pauses and the nudge firing log are removed; idle check stays. Migration 263 drops their two tables.
- [0208](decisions/0208-merger-changes-are-accepted-by-its-lead.md): the lead of a project, the merger's parent, accepts and reviews the changes of the workers a merger starts.
- [0211](decisions/0211-worker-folders-are-generic.md): workers get a shared `XDG_CACHE_HOME` and a `TMPDIR`; agent-net names no language or build tool.
- [0175](decisions/0175-friction-status.md): each friction report has a read state (new, read, triaged, fixed, wontfix, infra) with a history; the owner and the CTO set it with `friction_mark`, groups of duplicate reports close together, and `friction_find` pages with a cursor.
- [0174](decisions/0174-sign-in-on-the-browser-machine.md): sign in on the browser machine.
- [0173](decisions/0173-picker-quality.md): picker quality, proposed, settings off.
- [0172](decisions/0172-trust-approves-the-folders-own-mcp-servers.md): trust approves a folder's own MCP servers.
- [0171](decisions/0171-session-harness-switch.md): a switch of harness kept the CTO's context through a handover note and a conversation that resumes within 24 hours (removed 2026-12-13: a switch now starts fresh with the charter and notes), and the CTO's skill is delivered from the archive, not from a harness folder.
- [0170](decisions/0170-friction-reports.md): agents report what slowed them down with the hand-back or a step report; the gateway stores the lines after masking secrets, the CTO reads them with `friction_find`, and the Work tab shows the newest ones. The digest is T2.
- [0169](decisions/0169-skill-archive.md): skill archive, shipped.
- [0168](decisions/0168-every-tui-error-is-logged.md): every TUI error logged.
- [0167](decisions/0167-enter-takes-over-a-stale-herdr-attach.md): Enter takes over a stale herdr attach.
- [0224](decisions/0224-keep-herdr-current.md): the daemon updates a herdr older than its server or the machine it connects to, and never opens a newer one with an older client.
- [0166](decisions/0166-delegated-authority-table.md): the owner delegates authority by scope; one never list, one scope table, a `tool_decide` method that answers allow or no decision, and a Claude hook and charter text built from it.
- [0165](decisions/0165-cto-owner-words-are-approval.md): what the owner asks the CTO for is already approved; the CTO quotes his words in `owner_words`, the daemon checks them against what he typed, and the change runs at once, with nothing sent to you.
- [0164](decisions/0164-merge-queue-is-the-single-test-gate.md): the merge queue's CI is the single test gate; the daemon hand-back check is removed, workers run changed tests plus a small contract set, worktrees start from origin's default branch, and the tested train tip records its own post-merge test.
- [0163](decisions/0163-split-decisions-are-defects.md): proposed: find and fix decisions made in two places, with instructions to leads, workers and reviewers and one investigation a week per project; no register, no CI check.
- [0162](decisions/0162-one-model-choice-path.md): one path chooses every model: rankers, modifiers and a gate with locked and optional checks; a policy table per caller; only the gate can grant a launch.
- [0161](decisions/0161-pick-by-cost-per-accepted-result.md): pick by cost per accepted result, approved.
- [0160](decisions/0160-org-tree-and-scopes.md): the org tree is stored in the graph records: a `reports_to` edge kind, `agents.lead_session`, `sessions.started_by`, and a merger Agent per project (part T1).
- [0158](decisions/0158-gateway-notes-v1.md): gateway notes version 1: named notes in the owner judgment store, with scope, kind and rules that keep the start text short.
- [0159](decisions/0159-cto-default-charter.md): the CTO ships with a default agent-level charter, seeded once into empty fields only.
- [0156](decisions/0156-one-session-model.md): the CTO is an ordinary session with a role; one start path for it (part A).
- [0157](decisions/0157-cto-full-power-and-own-folders.md): the CTO has full built-in tools and a hook that allows easily reverted ops; it opens like a coding Claude session; the merger has its own folder (part B).
- [0002](decisions/0002-workers.md): workers, accepted. [0008](decisions/0008-operator-interface-and-worker-build.md): the operator interface, the owner as a sender, and how workers were built (the OpenCode command, isolation from the user's service, hand-back, notices, worktrees).
- [0009](decisions/0009-function-from-agents-md.md): FUNCTION is the project description read from AGENTS.md (the extraction rule), and announcing the task is required.
- [0007](decisions/0007-usage-and-session-text.md): CPU and memory per machine and session, the text of a session (owner only), and session counts.
- [0010](decisions/0010-tui-shows-usage-and-conversations.md): the TUI shows CPU, memory and conversations and is the only reader; `top` and `show` are removed.
- [0011](decisions/0011-opencode-sessions-stay-visible.md): OpenCode sessions survive a plugin reload; discovery looks back 7 days; dormant after 24 hours.
- [0012](decisions/0012-codex-peers.md): interactive Codex threads as peers (shared app server, queue, per-thread MCP server), and why Codex workers stay private.
- [0013](decisions/0013-peer-trust-and-hints.md): peer trust (a per-session switch, set by the owner, that lets a session act on peer requests without asking), the sender-relays rule, and hints about which session can help after a failed tool call (the hints were removed later).
- [0014](decisions/0014-delegation-policy.md): delegation policy (the owner set, per session or project, whether a session did the coding itself or handed it to a native subagent or a worker; removed on 2026-11-21, the per-turn context call stays).
- [0020](decisions/0020-worker-sandbox.md): unattended workers get a sandbox, not approval prompts (a level per project, Codex first). Amends 0002 W6.
- [0059](decisions/0059-worker-os-sandbox.md): an optional OS sandbox (bubblewrap on Linux) for Pi and OpenCode workers, per project in node.json; Claude and no-network starts are refused while it is on. Amends 0020.
- [0021](decisions/0021-network-integrations.md): one setup integrations question, answered once for the whole network.
- [0022](decisions/0022-component-graph-and-cto.md): built. A graph of components with charters, edges with modes, and a CTO agent in the TUI that changes it by conversation.
- [0230](decisions/0230-remove-maturity.md): the maturity levels, their defaults and the `maturity` charter fields are gone; node rules are plain settings. Removes the retired `delivery.handback_check` setting. Amends 0022 and 0086.
- [0231](decisions/0231-drop-the-dead-schema.md): migration 280 drops the tables and columns nothing reads or writes, then vacuums once. Step 1 of the database reset.
- [0232](decisions/0232-v06-schema-baseline-at-280.md): the schema baseline moves to version 280; a file from 1 to 279 is refused and names v0.6.81. Supersedes 0202 for the baseline number. Step 2 of the database reset.
- [0233](decisions/0233-one-database-package.md): the storage engine, the schema and the migrations live in `internal/db`; sqlc checks static queries against them, one package per domain. Amends 0232: the baseline is `schema.sql` plus `seed.sql`.
- [0234](decisions/0234-recorded-read-keys.md): a cached read is kept under the tables its statements read, recorded from the SQLite authorizer, not under a declared list. Amends 0107 and 0108.
- [0236](decisions/0236-agy-first-prompt-is-a-recorded-message.md): the first message of an agy start is recorded as a delivered agent-net message, under an ID the prompt names, so the session can reply to it. The CTO takes replies only.
- [0237](decisions/0237-remove-the-ninety-percent-block.md): the worker picker no longer blocks a provider for a window over 90 percent used; the pace room orders it, and only a used-up window blocks. Removes the `block90` gate step and policy column.
- [0238](decisions/0238-alibaba-quota-from-bl.md): the daemon reads the Alibaba token plan from `bl usage token-plan --output json` in the same quota loop and replaces quota-axi's `alibaba` entry, which fails with `bl_usage_malformed_json`. Every other provider stays on quota-axi.
- [0248](decisions/0248-pace-room-is-elapsed-less-used.md): a provider's pace room is the share of its window passed less the share used; running workers take nothing off it.
- [0023](decisions/0023-model-lists-for-every-harness.md): model lists for every harness, loose names resolved for all of them, recent success ranking, and the start gap counting only starts that ran.
- [0024](decisions/0024-session-names.md): a session's name is its project name, duplicates get ` 2`/` 3`, workers are `<project> worker <n>`, and a harness title goes to TASK.
- [0032](decisions/0032-enter-enters-the-session.md): Enter opens the selected session (like `e`); the read-only conversation view is removed.
- [0033](decisions/0033-session-names-are-owner-only.md): only the owner renames a session; an announce sets no name, and the upgrade clears names that announce had set. Replaces rule 5 of 0024.
- [0034](decisions/0034-cto-box-is-read-only.md): the CTO box is read-only and Enter opens the full CTO; the box input, send path and `o` key are removed.
- [0035](decisions/0035-cto-is-a-standard-agent.md): the CTO becomes a standard agent with a session; every owner-only change is a proposal the owner approves, and it reads only public data. Design: [design/cto-as-agent.md](design/cto-as-agent.md).
- [0025](decisions/0025-install-quota-axi.md): agent-net installs a pinned quota-axi in its own data folder; an owner-installed copy always wins.
- [0042](decisions/0042-graph-pixel-renderer.md): superseded by [0219](decisions/0219-graph-tab-is-a-list.md). It drew the Graph tab as a kitty or Braille picture.
- [0219](decisions/0219-graph-tab-is-a-list.md): the Graph tab is a list in org order; the picture, its renderers, pan, zoom, focus, mouse and animation are removed. Superseded by [0235](decisions/0235-remove-the-graph-tab.md).
- [0235](decisions/0235-remove-the-graph-tab.md): the Graph tab, agent card, Graph find, charter form and their keys are removed; the TUI has four tabs and the backend graph reads stay.
- [0027](decisions/0027-skills-and-mcp-management.md): skills and MCP servers across machines: inventory, a private skill store, owner-gated assignments with undo, scoped MCP federation, and guarded removal of native MCP entries. Retired by [0169](decisions/0169-skill-archive.md) task 5: the Tools tab and its rollout are gone; the decision text is history. Current behavior: [skill archive](reference.md#skill-archive), [shared MCP servers](mcp-registry.md).
- [0028](decisions/0028-tui-hidden-items.md): shared hide preferences for TUI sessions and project nodes, stored in the gateway's owner settings.
- [0015](decisions/0015-machine-display-name.md): machine display name (the owner names a machine once, from the TUI; every machine shows it).
- [0018](decisions/0018-admit-workers-by-machine-load.md): workers start by recent CPU and memory load, with a queue and a choice of machine by headroom.
- [0019](decisions/0019-opencode-worker-logins.md): OpenCode workers get a private data folder and a copy of all the owner's OpenCode logins; the OAuth sign-out risk and when to revisit.
- [0006](decisions/0006-phone-app.md): phone app, planned: same data and actions as the TUI, through one shared operator interface. Retired by [0216](decisions/0216-remove-the-phone-web-console.md).
- [0122](decisions/0122-web-console.md): the web console replaces the phone app: Desk and Sessions first, read and answer only. Retired by [0216](decisions/0216-remove-the-phone-web-console.md), which removes the phone console and keeps the bot OAuth MCP path.
- [0141](decisions/0141-picker-override-needs-a-human.md): an agent cannot override the worker picker without a human: the owner's words, quoted in the start as `owner_words`.
- [0166](decisions/0166-delegated-authority-table.md): the owner delegates authority by scope; one never list, one scope table, a `tool_decide` method that answers allow or no decision, and a Claude hook and charter text built from it.
- [archive/step2-design.md](archive/step2-design.md): protocol and message design for the gateway, daemon and Claude and Pi adapters. Still a good description of the wire protocol.
