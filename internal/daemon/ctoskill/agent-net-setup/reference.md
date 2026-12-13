# agent-net options reference (generated from the code of this agent-net version)

This file is generated from the code lists. Do not edit it by hand. Run `go generate ./internal/daemon/ctoskill`, or `go test ./internal/daemon/ctoskill -run TestReferenceMatchesCode -update`.

The screens, panels, keys and tools are named in docs/feature-map.md of the agent-net source tree.

## Node settings

Set with `graph_change` action `settings_set`, or `settings_change` area `values_write`, on a node.

| setting | values | default (growing) | differs by maturity |
|---|---|---|---|
| tests_before_merge | `optional`, `suite`, `suite-new-tests`, `suite-new-tests-review` | suite | experimental optional; early optional; mature suite-new-tests; critical suite-new-tests-review |
| merge_authority | `full`, `delegated`, `ask` | full | mature delegated; critical ask |
| worker_sandbox | sandboxed | sandboxed | same at every maturity |
| judge_consumers | free, charter, strict, escalate | charter | experimental free; early free; mature strict; critical escalate |
| deploy_rule | `brief`, `ask`, `owner` | brief | mature ask; critical owner |
| autonomy | off, wake | off | same at every maturity |
| wake_on_message | on, off | on | same at every maturity |
| work_mode | on_request, workers_code | on_request | same at every maturity |
| loop_every | a duration above zero, such as 4h | empty (no loop) | same at every maturity |
| loop_prompt | text sent on each tick | empty | same at every maturity |
| loop_mode | always, on_change | empty (always) | same at every maturity |
| loop_plan | a path inside the session folder, such as PLAN.md | empty | same at every maturity |

Maturity levels: experimental, early, growing, mature, critical.

A stored value may carry an explanation after ` - ` when it is read. `charter_set` takes the bare level and stores the explanation in `maturity_note`. The maturity defaults above come from the settings recipe, so they change with it.

## Other repo settings

| setting | default | meaning |
|---|---|---|
| max_agents | 0 | Maximum live agent sessions in a repo; zero means no limit. |
| workers.idle_timeout | 60m | Idle time before a worker is stopped. |
| sessions.compaction_threshold_percent | 80 | Compact a persistent non-worker session when its context fill reaches this percent. Claude, OpenCode (including the CTO), Codex and pi support compaction. A harness with no compaction command is reported on its session row. |

## Leads and the tree

The repo lead is the repo's owner agent unless `lead_set` names another. `lead_session` pins one session. A message from outside to a non-lead session is redirected to a live session of the lead agent; `repo:X` addresses the lead.

The org tree is a three-level pyramid, computed from the Repo leads (decision 0205): the CTO and the chief of staff under `owner`, each Repo lead under the CTO, and every other session of a Repo under its lead. A worker sits under the session that started it. A session whose lead is the CTO, and the chief, may start a request with the CTO. `reports_to` edges are labels only. `started_by` says `agent-net` or `owner`.

## Delegation and workers

The permission level of workers started in a project is the repo setting `workers.sandbox_level`: sandboxed.

A worker start leaves harness, model, provider, effort and machine empty to let the picker choose. Naming one needs the owner's words in `owner_words`, or the start is refused: ask the chief of staff, then start again quoting what the owner typed. The difficulty is judged automatically. `isolation` is `worktree` or `none`; `none` is for read-only or non-code work. `fixes` names a shipped change this work fixes with `fixes_severity` from 1 to 4, `continue` names an ended worker to continue, and `base` names the base branch. Worker harnesses: opencode, claude, pi, codex, agy.

## Worker profiles

A worker profile is a named harness, model and effort in the network roster, added with `worker_profile_add` and removed with `worker_profile_remove`. Fields: `name`, `harness`, `model`, `effort`, `machines` (empty means any machine with the harness) and `test` (a short real start before saving). Harnesses: `opencode`, `claude`, `pi`, `codex`, `agy`. A profile resolves on a machine by exact model id, then by the same model name under another provider when that match is unique. The picker scores a profile from its model and effort.

## Worker providers and protected providers

A start's provider is the quota provider of its model id, or the harness name when the id names none. With no explicit allowlist, workers may use the subscription providers: the `claude`, `codex` and `agy` harnesses, the `codex`, `opencode-go` and `alibaba` quota providers, and any provider with a fresh quota reading. Pay-per-use providers, such as `openrouter` and the `opencode/` provider, need an explicit list. `settings_change` area `worker_providers` sets the list; an empty list restores the defaults. `settings_change` area `protected_providers` reserves providers for the owner's orchestrator, with a reason; a protected provider is never chosen for a worker.

## Quotas

A quota reading comes from quota-axi on the machine that holds the logins. The network keeps the newest reading and uses it to choose a model and admit a start. Pace is `ahead`, `on_pace`, `behind`, `unknown`. A provider above 95% of a window is skipped for a loose model name; an exact model id still works, with a warning. A stale or failed reading is shown but never used to choose or refuse. A window may be exhausted. The picker and the worker floors read the worst window that serves the model.

## Notifications

Desktop notifications are one owner preference per machine: `notification_settings` with `disabled` true or false, or `settings_change` area `notifications`. The daemon shows one when a session waits for the owner's input. A holder reports a finished step with `agent_step_report`; an ask is answered with `agent_message_reply`, never with a step result.

## Integrations

`settings_change` area `integrations` sets the network's setup answers for every machine. Each machine applies them at its next daemon start or within a minute.

| item | question |
|---|---|
| `claude_peer_messages` | Claude: accept messages from your other agents |
| `codex_tools` | Codex: call agent-net tools without asking |
| `claude_policy_hook` | Claude: add your node's charter to each prompt |
| `claude_needs_hook` | Claude: show "Needs you" in the TUI |
| `claude_workers_mod` | Claude: show your workers above the prompt |
| `quota_axi` | Quota: read your subscription quotas with quota-axi |

`harness_updates` is also an integration. Its saved field is inverted (`harness_updates_off`), so an older saved answer defaults to on.

## Skills

`skill_archive` stores skill versions (add from a machine folder or a Git URL, list, read, remove, undo, intake, promote). `skills` actions: set, effective, undo. It stores inherited skill lists on global, repo and agent nodes, and a session gets the skills of its node in its own folder when it starts. The CTO sets skills when the owner asks. `mcp_change` covers shared MCP servers; every registered server is global.

## Notes

Scopes: `agent`, `project`, `owner`. Kinds an agent writes: `feedback`, `fact`, `reference`. The owner rule kind is written only by the owner. Limits: 20 notes per find, 5 of its own note names in a session's start text, 3 similar notes on a write, and a note is stale after 30 days. Nothing is deleted by age. Write with `agent_note_write` and read with `agent_notes_find`.

## Delivery

Steps: accept, review, test, approve, merge, release, deploy, verify.

Results: pass, fail, needs_owner, close. `waiting` is a question's reply, not a step result.

Step owners (`delivery_owner_set`):

| step | owners |
|---|---|
| accept | @caller, node <name>, @owner |
| review | @caller, node <name>, @owner |
| test | @merger, @caller, node <name>, @github, @owner |
| approve | @caller, node <name>, @owner, @delegate, @none |
| merge | @merger, @caller, node <name>, @github, @owner |
| release | @merger, @caller, node <name>, @owner |
| deploy | @caller, node <name>, @owner |
| verify | @caller, node <name>, @owner |

Review is required from difficulty `hard` or risk `4`; evidence independence is none, session, family.

`session_change` action `merger_start` starts the project's merger and assigns it the test and merge steps; `merger_stop` ends the merger session and its running tests, gives the steps it claimed back to the queue, and returns the steps to the caller. A new `merger_start` ends the old merger the same way, so a project never has two. A release after merge can also be assigned to `@merger` with `delivery_owner_set` step `release`, `after_merge` true.

A deploy step runs only when the deploy rule is not `brief`; with `brief` the caller deploys as briefed. Step reminders wait `2h` and a stuck step is reported after `12h`.

## Edges

Stored kinds for `edge_set`: depends, deploys, accepts, reviews, tests, tests_after_merge, approves, approves_deploy, merges, releases, delivery_deploys, verifies, reports_to. A `depends` edge goes from consumer to provider, and `*` is allowed as the consumer. A `deploys` edge goes from deployer to app. The delivery kinds go from the step owner node to the repo. `reports_to` is refused: the org tree follows Repo leads (decision 0205).

Rules: normal delivers with ordinary peer guidance; auto delivers with peer trust; ask holds for the owner; never refuses.

## Scopes

A scope is authority the owner delegates to a role node. `scope_set` takes an agent in `node`, a kind, an over target and an optional note (`value` through `graph_change`). Since decision 0166 a session whose role holds the scope may do that action without asking the owner. A scope never covers deleting data, spending money or using secrets.

Kinds: asks, admin, merge, release, deploy, review, permissions. Over: `all`, `repo:X`, `agent:X`.

### review - review and accept changes

- Shell: `git (status|log|diff|show|blame|ls-files|ls-tree|rev-parse|rev-list|describe|shortlog|grep|show-ref|merge-base|cat-file)( .*)?`, `git branch( (--list|--show-current|-a|-r|-v|-vv))*`, `(ls|cat|head|tail|wc|grep|rg|pwd|stat|file)( .*)?`, `gh pr (view|diff|checks|list|status)( .*)?`
- Tools: `agent_step_report`

### merge - merge

- Shell: `git (merge|rebase|commit)( .*)?`, `git push( (-u|--set-upstream))? [A-Za-z0-9._-]+ (main|master|HEAD:main|HEAD:master)`, `gh pr merge( .*)?`

### release - release

- Shell: `git tag( .*)?`, `git push( [A-Za-z0-9._-]+)? (--tags|refs/tags/\S+|v[0-9]+(\.[0-9]+)+\S*)`, `gh release (create|upload|view|list)( .*)?`, `(\./)?scripts/(release|dist)[A-Za-z0-9._-]*\.sh( .*)?`

### deploy - deploy

- Shell: `(\./)?scripts/deploy[A-Za-z0-9._-]*\.sh( .*)?`

### permissions - apply approved permissions

- cto_op: `permission_apply`

### admin - run admin tools

- Tools: `agent_bar_edit`, `agent_project_add`, `agent_worker_profile_add`, `agent_worker_profile_remove`
- cto_op: any method except the owner-only actions

The answer from the scope check is allow or no decision, never block: a call outside every scope falls back to the harness's own permission prompt. The Claude hook, Codex command approvals and OpenCode permission prompts answer through `tool_decide`. Pi has no permission prompt; it only reads the Delegated authority line.

## Charter

| field | levels | size and meaning |
|---|---|---|
| purpose | repo | one sentence, up to 160 characters. What the project is. |
| maturity | repo | one line. Repo enum: experimental, early, growing, mature or critical. |
| accepts | agent | at most 6 items, short phrases separated by semicolons or newlines. What work this project's agent takes on when other agents ask. |
| refuses | global, repo, agent | at most 6 items, short phrases separated by semicolons or newlines. What work the agent declines and where to redirect it. |
| feature_requests | agent | names and pointers. How an agent should raise an idea for new work. |
| escalate | agent | at most 6 items, short phrases separated by semicolons or newlines. What the agent must bring to the owner or its architect. |
| maturity_note | repo | one line. Optional one-line explanation of repo maturity. |
| rules | global, repo, agent | short free text. Taste and house rules, at any level. The code never interprets them. |
| work_mode | global, repo, agent | one value. Who writes code: workers_code (the session designs and reviews, agent-net workers write all code, no owner ask per task) or on_request (the default: hand a task to a worker only when the owner asks). |

A value holds at most 2048 bytes. Budget about 1200 characters for the whole charter because the project's agent reads it every turn. Neighbours see only the first 40 characters of `accepts` and `refuses`, so put the main item first. `purpose` is one sentence up to 160 characters. `accepts`, `refuses` and `escalate` hold at most 6 items. A value that looks like an IP address, a token or an absolute path gets a warning; never put secrets in a charter. Put detail in the project's AGENTS.md.

## Permissions, tools and the rest

- `cto_op` method `permission_apply` grants Claude Code permission rules or folder trust with the owner's words in `owner_words`. An agent that needs a permission asks the chief of staff or the CTO with a message; nothing is stored for later.
- `agent_step_report` with the owner's words in `owner_words` passes or fails an approval step the owner or a delegate decides, from any session that is not a worker. `cto_op` method `delivery_owner_answer` completes the other @owner delivery steps on the owner's words. `loop_resume` restarts a paused loop by its node id on his words.
- `session_change` action `trust` for a folder, and `mcp_servers` to approve or disable a folder's `.mcp.json` servers. Shared MCP servers use `mcp_change`.
- `bar_edit` adds, edits or removes a project's bar rules; one rule is one line of at most 400 characters.
- Role models are settings: `cto.models`, `chief.model` and `merger.models`. Each is an ordered list of candidates, one per line as harness, provider, model and effort; the first one that can run now is used.
- Owner sessions use harness `claude` by default; `opencode`, `codex`, `pi` and `agy` are also supported. An empty model leaves the choice to the harness, and agent-net sets no default owner-session model.
- Placement: `projects_layout` scans the owner's home folder for git repos and worktrees, within a bounded depth and count, and caches the result. `cto_placement_memory` saves the owner's placement answers.

## Auto compaction

Compaction applies to persistent sessions, not workers. The threshold is a percent of the context window. Idle compaction compacts a session whose provider prompt cache has expired and whose context is above the token floor. The cache window says how long a provider keeps its prompt cache; the idle trigger fires one tenth of the window before it expires. The stall timeout warns about a busy session that stops reporting, and does not compact it.

| key | levels | default | meaning |
|---|---|---|---|
| `sessions.compaction_threshold_percent` | network, repo, agent | 80 | Compact a persistent non-worker session when its context fill reaches this percent. Claude, OpenCode (including the CTO), Codex and pi support compaction. A harness with no compaction command is reported on its session row. |

## Settings by prefix

Every key in standard.yaml, grouped by the part before its first dot. Each row is read from the recipe. Tier 1 means decide with the owner, tier 2 means raise it when it applies, and tier 3 means leave the default.

### Bare keys

| key | levels | default | values or range | tier | description |
|---|---|---|---|---|---|
| `max_agents` | repo | 0 | min 0 | 2 | Maximum live agent sessions in a repo; zero means no limit. |

### `charter.*`

| key | levels | default | values or range | tier | description |
|---|---|---|---|---|---|
| `charter.judge_consumers` | network, repo | charter | free, charter, strict, escalate | 2 | How the node judges consumer requests. |
| `charter.autonomy_mode` | network, repo | off | wake, off | 3 | Whether an idle agent may be woken to continue. |
| `charter.wake_on_message` | network, repo, agent | on | on, off | 3 | Whether an offline session is woken by a message. |

### `chief.*`

| key | levels | default | values or range | tier | description |
|---|---|---|---|---|---|
| `chief.model` | network | codex · openai · gpt-6.1-sol · medium | - | 3 | Ordered model list of the chief of staff session, one full candidate per line as harness, provider, model and effort. The first candidate that can run now is used (decision 0162). |

### `cto.*`

| key | levels | default | values or range | tier | description |
|---|---|---|---|---|---|
| `cto.models` | network | opencode · claude · anthropic · opus | - | 3 | Ordered model list of the CTO session, one full candidate per line as harness, provider, model and effort. The first candidate that can run now is used (decision 0162). |

### `delivery.*`

| key | levels | default | values or range | tier | description |
|---|---|---|---|---|---|
| `delivery.pipeline.review.required_risk` | network, repo | 4 | min 1, max 4 | 1 | The lowest risk score that requires review, in addition to difficulty and sensitive paths. |
| `delivery.pipeline.review.required_from` | network, repo | hard | very_complex, hard, normal, simple, trivial | 1 | The lowest difficulty that requires review. |
| `delivery.pipeline.review.independent` | network, repo | none | none, session, family | 1 | How independent review evidence must be. |
| `delivery.pipeline.review.requires` | network, repo | [] | - | 1 | Steps that must pass before review. |
| `delivery.pipeline.merge.requires` | network, repo | [accept, review, test:suite] | - | 1 | Evidence required before merge. |
| `delivery.pipeline.merge.approver` | network, repo | none | none, delegate, owner | 1 | Who approves the merge step. |
| `delivery.pipeline.deploy.approver` | network, repo | none | none, delegate, owner | 1 | Who approves the deploy step. |
| `delivery.handback_check` | network, repo | empty | - | 2 | Retired (decision 0164). The daemon no longer runs a hand-back check; the merge queue's CI is the single test gate. The value stays readable for old projects. |

### `loop.*`

| key | levels | default | values or range | tier | description |
|---|---|---|---|---|---|
| `loop.every` | repo, agent | 0s | min 0s | 3 | How often agent-net wakes the repo's lead agent to keep working toward its purpose; 0s means no loop. |
| `loop.prompt` | repo, agent | empty | - | 3 | The text a loop tick sends after "your purpose is ...", instead of the default sentence; empty means the default. |
| `loop.mode` | repo, agent | always | always, on_change | 3 | Whether every loop tick is sent (always) or a tick with nothing new is skipped (on_change). |
| `loop.plan` | repo, agent | empty | - | 3 | A plan file, relative to the session's folder, that each loop tick names; empty means none. |

### `merger.*`

| key | levels | default | values or range | tier | description |
|---|---|---|---|---|---|
| `merger.models` | network | claude · anthropic · claude-opus-5-5 | - | 3 | Ordered model list of the merger sessions, one full candidate per line as harness, provider, model and effort. The first candidate that can run now is used (decision 0162). |

### `picker.*`

| key | levels | default | values or range | tier | description |
|---|---|---|---|---|---|
| `picker.ceiling_rule` | network | false | - | 3 | Make the benchmark ceiling a limit. A model whose benchmark ceiling is below the work takes it only when the low end of its own record is at least the low end of the best proven model's. Otherwise it is left out for that bucket. |

### `sessions.*`

| key | levels | default | values or range | tier | description |
|---|---|---|---|---|---|
| `sessions.compaction_threshold_percent` | network, repo, agent | 80 | min 1, max 100 | 3 | Compact a persistent non-worker session when its context fill reaches this percent. Claude, OpenCode (including the CTO), Codex and pi support compaction. A harness with no compaction command is reported on its session row. |

### `workers.*`

| key | levels | default | values or range | tier | description |
|---|---|---|---|---|---|
| `workers.sandbox_level` | network, repo | sandboxed | sandboxed | 1 | How far a worker's permissions are limited. |
| `workers.env` | network, repo | [] | - | 3 | Variables added to every worker, as NAME=value. $NAME in a value is the worker's own variable, so TOOL_HOME=$XDG_CACHE_HOME/tool keeps a tool's folder inside the workers' cache. |
| `workers.idle_timeout` | network, repo | 60m | min 1ns | 3 | Idle time before a worker is stopped. |
| `workers.max_per_machine` | network | 12 | min 1 | 3 | Maximum concurrent workers on one machine. |
| `workers.cpu_target` | network | 75.0 | min 0.01, max 100 | 3 | CPU target for worker admission, as a percent. A worker waits while the CPU in use, averaged over the last minute, is at or above it. |
| `workers.memory_reserve` | network | max(workers.memory_reserve_min, host RAM * workers.memory_reserve_share) | min 1 | 3 | Bytes kept free when admitting a worker. |

