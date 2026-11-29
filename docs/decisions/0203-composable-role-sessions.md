# 0203 - Composable role sessions

Date: 2026-11-29

Status: done. Parts 2C.1 to 2C.8 are in. The chief and the CTO both run on the
shared role engine. The CTO's launch options and its harness-switch handover
come from its roleSpec and the shared helpers. Its Claude job and its Codex and
OpenCode private servers start on the engine, and its harness pick goes through
it. A chief built from the CTO's spec differs only in MCP profile, prompt,
skills, folder, model list and pin. One rule stays: only the process tree of the
CTO's own private job or server is a CTO peer (`isCTOPeer`), so a role with the
agent profile never reaches the CTO's tools. See "Parts" below.

The owner asked that the CTO and the chief of staff run on the same session
machinery. They should differ only in what MCP tools they have access to and in
their initial prompt, instructions, skills, folder, model list and gateway role
pin. Roles should be composable so someone can recreate the chief of staff
straight from the CTO definition.

Decision 0171 set the principle ("One session model. The CTO and the chief use
the ordinary session machinery, with no special case for a role") and moved the
chief of staff onto `session_start.go` (`chief_start.go`). The CTO still runs
three bespoke harness engines (`cto.go`, `cto_claude.go`, `cto_codex.go`,
`cto_runtime.go`, `cto_handover.go`). Keeping two separate lifecycles causes
drift in startup, resume, wake, handover, permissions and model fallback.

## Decisions

1. **One composable role engine.** `internal/daemon/role_session.go` owns the
   shared lifecycle for every managed role session: status check, cleared check,
   wakeable-offline check, model picking through the 0162 gate
   (`pickRoleOnMachine`), folder creation and Claude trust, session start
   (`session_start.go`), waiting for registration, gateway role pin, and the
   periodic ensure loop with failure backoff.
2. **A role is data (`roleSpec`), not a harness engine.** Each role declares a
   `roleSpec` describing only what varies between roles:
   - Role name and model list key (`protocol.RoleChief` / `chief.model`,
     `protocol.RoleCTO` / `cto.models`, or any custom role).
   - MCP access profile (`toolcatalog.RoleCTO` for CTO, `toolcatalog.RoleAgent`
     for chief of staff).
   - Initial prompt and instructions.
   - Skills assigned to the role (for example `agent-net-setup` for CTO).
   - Working folder (`<state>/chief`, `<state>/cto`).
   - Gateway status lookup and role pin (`chief.get` / `chief.set`,
     `cto` registration / pin).
   - Loop interval, retry backoff and optional run gate (for example, only the
     machine holding the CTO identity runs the chief loop).
3. **Built on the ordinary session stack.** Role sessions start, resume, wake,
   switch harness and open in herdr through `session_start.go`,
   `session_conversations` and the decision 0046 enter path. No harness engine
   branches on a role's name; it reads the composed MCP profile, instructions,
   skills and settings from the role spec.
4. **Chief can be recreated from CTO.** Because both roles are `roleSpec` values
   fed to the same engine, constructing a chief spec from a CTO spec only swaps
   the MCP profile (`RoleCTO` to `RoleAgent`), initial prompt, skills, folder,
   model list and gateway pin.

## Parts

The owner approved Option B on 2026-11-29. Parts 2C.1 to 2C.4 put the CTO's
launch options and its handover helpers on the shared code. They did not move
the CTO's runtimes. Option B moves the runtimes in four more parts (2C.5 to
2C.8). Each part is small and changes nothing the owner sees.

### Part 2C.1 - ADR 0203 and shared role engine (done)

- Wrote this ADR and `role_session.go` (`roleSpec`, `roleStatus`,
  `ensureRoleSession`, `waitRoleStarted`, `runRoleLoop`).
- The chief declares `chiefRoleSpec()` and runs on the engine. A test with a
  custom `roleSpec` shows the engine is not tied to the chief.

### Part 2C.2 - Composable MCP profile, instructions, skills and handover (done)

- A `roleSpec` drives the MCP profile (`toolcatalog.RoleCTO` or
  `toolcatalog.RoleAgent`), the instructions, the skills and the harness-switch
  handover.
- Full power, role skills and the initial prompt apply only to local role
  launches.

### Part 2C.3 - CTO Claude and Codex launch options on `roleSpec` (done; runtimes not moved)

- `ctoRoleSpec()` declares the CTO: the `cto` MCP profile, full power, auto
  memory off, its brief, `<state>/cto` and `cto.models`.
- The CTO's Claude and Codex launch options come from that spec through the
  shared code. `cto_claude.go` and `cto_codex.go` still start the CTO's
  sessions.

### Part 2C.4 - CTO OpenCode launch helpers and handover helpers on shared code (done; runtimes not moved)

- The OpenCode role launch helpers are shared in `session_start_opencode.go`.
  The CTO's model pick uses the shared pick path.
- The handover note helpers are in `role_handover.go`. The CTO uses them with
  its own note layout.
- `cto_runtime.go`, `cto.go` and `cto_handover.go` still own the CTO's runtime
  lifecycle.

### Part 2C.5 - Chief resume full power and a live `roleHandover` (done)

- A resumed chief gets `AutoMemoryOff` and `FullPower` through
  `claudeStartSpec`, as its start does. Its resumed Claude session keeps
  `autoMemoryEnabled: false` and `crossSessionInbound: "accept"`.
- `ctoHandover` calls `roleHandover`, so the shared handover runs in production
  on every CTO harness switch. The CTO's note text, owner messages section,
  `handover_note` update, stop of a handover the CTO moves back to, and
  background model layer are unchanged.
- `roleHandover` writes the note before it checks the target's conversation.
  A conversation is dropped only after its note is written. The switch callers
  in `cto_settings.go` and `cto_runtime.go` still call `ctoSwitchConversation`.
  After a handover that already switched, that call changes nothing. With no CTO
  session ID yet, it does the switch.
- The chief's `chiefClaudeSettings()` shim is gone.
- Tests that hold this part: `TestRoleSessionChiefFromCTORoleSpec` (the chief
  built from the CTO's spec launches and pins as the real chief does),
  `TestRoleSessionMCPProfileIsolation` (the `agent` profile drops the CTO server
  on Claude, Codex and OpenCode), `TestResumedChiefKeepsItsFullPower`,
  `TestCTOHandoverDropsAStaleTargetConversation`,
  `TestCTOHandoverKeepsTheTargetConversationWhenTheNoteFails` and
  `TestCTOFallbackToAnotherHarnessWithANewConversationStartsFresh`.
- Not done here: the CTO's Claude, Codex and OpenCode sessions still start in
  `cto_runtime.go`, `cto_claude.go`, `cto_codex.go` and `session_role.go`. So
  the CTO and the chief do not yet run through the same engine.

### Part 2C.6 - CTO Claude runtime on `role_session.go` and `session_start.go` (done)

- A role can keep its Claude session as a private background job that the
  daemon owns. `role_session.go` has the engine for it: `claudeRoleJob` (the
  job's name, folder, skills, labels, runtime record and lock, with a `Spec`
  that gives the role's `roleSpec`), `startRoleClaude` (start, keep, adopt and
  the retry with a new conversation when Claude Code refuses the resume),
  `bindRoleClaude`, `adoptRoleClaude`, `detachRoleClaudeLocked` and
  `stopRoleClaude`. No step branches on a role's name.
- The launch is `launchLocalRoleClaude` in `session_start.go`. It refuses a
  caller that is not the local role engine, checks the role options with
  `validateRoleStartOptions`, checks the Claude binary, makes and trusts the
  folder, and starts the job with `claudeStartSpec` and `startBackground`.
- The CTO's Claude is `ctoClaudeJob()`: `ctoRoleSpec`, the `agent-net-cto`
  job in `<state>/cto/claude`, and the `d.claudeCTO` record under `cto.mu`.
  `claudeCTOSend`, the Claude branch of `ctoEnter` and the restart after an
  unconfirmed delivery all call `startRoleClaude` with it.
  `startClaudeRole`, `startClaudeRoleWith` and `startClaudeRoleOnce` are gone,
  and `TestNoPrivateCTOLauncher` keeps them out.
- Unchanged: the folder, the process-tree check of `cto-mcp` (`isCTOPeer` and
  the starting flag), `IsClaudeCTOJob`, adoption after a daemon restart, the
  restart notice, the delivery restart's first prompt that is not the owner's
  words, the transcript the timeline reads, and the herdr attach plan
  (decision 0046). No lock is held across a call to another process.
- Not as first planned: the CTO's Claude does not start through
  `ensureRoleSession`. That path starts an owner session that the gateway
  lists, and the CTO's Claude must stay a private job whose process the daemon
  knows, so `cto-mcp` can admit only its tree. `cto_claude.go` stays, slimmed
  to the CTO's sends, frames, new conversation, events and transcript. The
  Claude branch of `ctoEnter` stays for the attach plan.
- Tests that hold this part: `TestRoleSessionClaudeJobLifecycle` (a role that
  is not the CTO starts, keeps, adopts, falls back to a new conversation and
  stops on the engine, and is never a CTO peer),
  `TestRoleSessionClaudeJobLaunchIsLocalOnly`, `TestCTOClaudeJobIsTheCTORoleSpec`
  and `TestNoPrivateCTOLauncher`.

### Part 2C.7 - CTO Codex and OpenCode runtimes and `selectedCTOHarness` (done)

- A role can keep its Codex or OpenCode session in a private server that the
  daemon owns. `role_private_servers.go` has the engine for it, with no branch
  on a role's name. For Codex: `codexRoleServer` (folder, label, skills, the
  `roleSpec`, the runtime record `codexRoleRuntime` and its lock, where the
  role stores its thread, and the note and answer handlers), `startRoleCodex`
  (start, keep, reap a crash and load the thread), `detachRoleCodexLocked` and
  `stopRoleCodex`. For OpenCode: `openCodeRoleServer`, `startRoleOpenCode`,
  `detachRoleOpenCodeLocked` and `stopRoleOpenCode`.
- The launches are `launchLocalRoleCodex` in `session_start_codex.go` and
  `launchLocalRoleOpenCode` in `session_start_opencode.go`. Each refuses a
  caller that is not the local role engine and checks the role's options with
  `validateRoleStartOptions`. The OpenCode launch strips the owner's config
  (`ctoOwnerConfig`), adds the role's agent (`applyOpenCodeRoleConfig`) and
  skills (`openCodeSkillsConfig`), and starts the server through
  `serveOpenCodePrivate`. The `cto` profile, not the role's name, adds the
  `cto-mcp` server and the `AGENT_NET_CTO` mark.
- The CTO's servers are `ctoCodexServer()` (`ctoRoleSpec`, `<state>/cto/codex`,
  `d.codexCTO`) and `ctoOpenCodeServer()` (`ctoOpenCodeRoleSpec`,
  `<state>/cto`, `d.cto`), both under `cto.mu`. `cto.go`, `cto_runtime.go`,
  `delivery_opencode.go` and the stop paths call the engine.
  `spawnCodexCTO`, `waitCodexCTO`, `detachCodexCTOLocked`, `stopCodexCTO`,
  `loadCodexCTOThread`, `startOpenCodeRole`, `detachOpenCodeCTOLocked` and
  `stopOpenCodeCTO` are gone, and `TestNoPrivateCTOLauncher` keeps them out.
  It also keeps any process start out of the CTO's files and
  `delivery_opencode.go`.
- `pickRoleHarness` in `role_session.go` asks a role's pick and moves the role:
  the fallback save, handover and conversation switch, and the new
  conversation's save and clear. `selectedCTOHarness` calls it with the CTO's
  steps and keeps only its model record.
- Unchanged: the folders, the private servers apart from the owner's shared
  ones, the `cto-mcp` process-tree check (`isCTOPeer` reads `d.codexCTO.pid`
  and `d.cto.pid`), the stripped owner config, the skill roots, the CTO's
  notes and answers on Codex, its compaction, its timeline reads, owner-words
  checks and the herdr enter plan (decision 0046). No lock is held across a
  call to another process.
- Not as first planned: as for Claude in Part 2C.6, the CTO's Codex and
  OpenCode do not start through `ensureRoleSession`, because they must stay
  private servers whose process the daemon knows. `cto_codex.go` stays,
  slimmed to the CTO's sends, notes, answers, thread record, timeline and
  enter plan.
- Tests that hold this part: `TestRoleSessionCodexServerLifecycle` and
  `TestRoleSessionOpenCodeServerLifecycle` (a role that is not the CTO starts,
  keeps, recovers from a crash and stops its servers on the engine, and is
  never a CTO peer), `TestRoleSessionPrivateServerLaunchIsLocalOnly`,
  `TestCTOPrivateServersAreTheCTORoleSpec`, `TestRoleSessionHarnessPick` and
  `TestNoPrivateCTOLauncher`.

### Part 2C.8 - End-to-end verification, dead-code removal and final docs (done)

- The parity checks run again with the CTO on the shared engine.
  `TestRoleSessionChiefFromCTORoleSpec` starts a chief from the CTO's spec and
  checks it launches, pins and is never a CTO peer.
  `TestRoleSessionMCPProfileIsolation` checks that the agent profile drops the
  CTO's MCP server, hook and environment on Claude, Codex and OpenCode.
- Dead CTO-only code is gone: `ctoConfigData`, the `errRoleServerStopped` alias
  and the `sessionRole`, `roleCTO` and `claudeRoleDir` wrappers. The CTO's
  folders did not change. `TestNoPrivateCTOLauncher` bans `ctoConfigData`.
- `docs/reference.md` and this ADR are final.

## Non-goals

- Changing the CTO's or chief's tool permissions or gateway authority rules.
- Changing herdr enter rules (decision 0046) or the model gate (decision 0162).
- Adding new gateway tables or migrations.
