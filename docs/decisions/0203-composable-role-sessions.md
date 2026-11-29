# 0203 - Composable role sessions

Date: 2026-11-29

Status: in progress. The chief runs on the shared engine. The CTO's launch
options come from its roleSpec, but its lifecycle is not yet on the engine.
See the status note under Part 2C.5.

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

## Five-part plan

The work ships in five small, release-safe parts in order:

### Part 2C.1 - ADR 0203 and shared role engine (zero behaviour change)

- Write this ADR (0203) and list it in `docs/README.md`.
- Add `internal/daemon/role_session.go` with `roleSpec`, `roleStatus`,
  `ensureRoleSession`, `waitRoleStarted`, and `runRoleLoop`.
- Migrate `internal/daemon/chief_start.go` to declare `chiefRoleSpec()` and
  delegate `chiefLoop` and `ensureChief` to `role_session.go` with zero
  behaviour change.
- Test the generic engine in `internal/daemon/role_session_test.go`, including
  a custom `roleSpec` to prove the engine is not tied to chief.

### Part 2C.2 - Composable MCP profile, instructions, skills and handover

- Extend `session_start.go` and `role_session.go` so a `roleSpec` drives the
  MCP server/profile (`toolcatalog.RoleCTO` vs `toolcatalog.RoleAgent`),
  developer/initial instructions, skills and harness-switch handover
  (`session_conversations` + handover note) generically across harnesses.
- Keep existing CTO and chief behaviour unchanged while the seam lands.

### Part 2C.3 - Fold CTO Claude and Codex runtimes onto `roleSpec`

- Declare `ctoRoleSpec()` with `toolcatalog.RoleCTO`, CTO instructions,
  `agent-net-setup` skill, `<state>/cto` folder and `cto.models`.
- Route CTO on Claude Code and Codex through `role_session.go`,
  `session_start.go`, `session_conversations` and herdr, replacing
  `cto_claude.go` and `cto_codex.go`.

### Part 2C.4 - Fold CTO OpenCode runtime and handover onto `roleSpec`

- Route CTO on OpenCode and harness-switch handover through `role_session.go`
  and the shared handover path, removing `cto_runtime.go`, `cto_handover.go`
  and bespoke CTO harness glue in `cto.go`.

### Part 2C.5 - Verification and cleanup

- Verify end to end that CTO and chief of staff run through the exact same
  engine and that recreating a chief spec from the CTO spec works with only
  profile, prompt, skills, folder, model list and pin changed.
- Remove any remaining dead CTO-only shims and update docs.

**Status (2026-11-29).** Partly done. What holds:

- The chief's Claude resume passes `AutoMemoryOff` through the same
  `claudeStartSpec` as its start. The `chiefClaudeSettings()` shim is gone.
- `TestRoleSessionChiefFromCTORoleSpec` recreates the chief from the CTO's
  `roleSpec` with only the fields above swapped. Its launch input equals the
  chief's, and it launches and pins through `ensureRoleSession`.
- `TestRoleSessionMCPProfileIsolation` shows that the `agent` profile drops the
  CTO's MCP server on Claude, Codex and OpenCode.
- `TestRoleHandoverWritesNoteAndSwitchesConversations` runs the CTO too.

What does not hold yet:

- The CTO's lifecycle is not on the shared engine. Its Claude, Codex and OpenCode
  sessions start in `cto_runtime.go`, `cto_claude.go`, `cto_codex.go` and
  `session_role.go`, and its harness switch runs `ctoHandover` in
  `cto_handover.go`. Only the chief goes through `ensureRoleSession`. So the
  CTO and the chief do not yet run through the exact same engine.
- `roleHandover` in `role_handover.go` has no production caller. The tests call
  it, but no switch does.
- So `cto_claude.go`, `cto_codex.go`, `cto_runtime.go` and `cto_handover.go`
  are not dead yet. They need moving, not deleting. Deciding how to move them
  is open; see the lead's review.

## Non-goals

- Changing the CTO's or chief's tool permissions or gateway authority rules.
- Changing herdr enter rules (decision 0046) or the model gate (decision 0162).
- Adding new gateway tables or migrations.
