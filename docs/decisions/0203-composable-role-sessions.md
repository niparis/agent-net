# 0203 - Composable role sessions

Date: 2026-11-29

Status: in progress. Parts 2C.1 to 2C.5 are in. The chief runs on the shared
engine. The CTO's launch options and its harness-switch handover come from its
roleSpec and the shared helpers. Its Claude, Codex and OpenCode runtimes still
start in their own files. Parts 2C.6 to 2C.8 move them. See "Parts" below.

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

### Part 2C.6 - CTO Claude runtime on `role_session.go` and `session_start.go` (open)

- The CTO's Claude start, resume and wake go through `ensureRoleSession` and
  `session_start.go`, as the chief's do.
- `cto_claude.go` and the Claude branch of `cto_runtime.go` are removed.

### Part 2C.7 - CTO Codex and OpenCode runtimes and `selectedCTOHarness` (open)

- The CTO's Codex and OpenCode private-server runtimes start through
  `session_start.go`. Each keeps its private server, so the CTO's server stays
  apart from the owner's.
- `selectedCTOHarness` in `cto_runtime.go` picks the harness through
  `role_session.go`.
- `cto_codex.go` and the OpenCode runtime in `cto.go` are removed.

### Part 2C.8 - End-to-end verification, dead-code removal and final docs (open)

- Run the CTO-versus-chief parity checks again, now with the CTO on the shared
  engine. Check that a chief built from the CTO's spec changes only the profile,
  prompt, skills, folder, model list and pin.
- Remove any dead CTO-only code that is left.
- Update `docs/reference.md` and this ADR. Say that all parts are done only when
  they are.

## Non-goals

- Changing the CTO's or chief's tool permissions or gateway authority rules.
- Changing herdr enter rules (decision 0046) or the model gate (decision 0162).
- Adding new gateway tables or migrations.
