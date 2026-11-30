package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/niparis/agent-net/internal/daemon/ctoskill"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
	"github.com/niparis/agent-net/internal/toolcatalog"
)

// ctoRoleModels is the CTO's ordered model list: a setting on a fresh
// install, and today's active harness and model migrated into a one-entry
// list on an install that already had them (decision 0162). An entry with no
// model means that harness's own default, which is read live.
func (d *Daemon) ctoRoleModels(ctx context.Context) ([]protocol.RoleModel, error) {
	var raw, harness, activeModel string
	var perHarness ctoHarnessModels
	err := d.st.db.QueryRow(`SELECT models, active_harness, active_model, opencode_model, claude_model, codex_model FROM cto WHERE id=1`).
		Scan(&raw, &harness, &activeModel, &perHarness.OpenCode, &perHarness.Claude, &perHarness.Codex)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// A fresh install: the setting is the default list.
		return d.roleModelsFromSetting(ctx, protocol.RoleCTO)
	case err != nil:
		return nil, err
	case raw != "":
		models, perr := protocol.ParseRoleModels(raw)
		if perr != nil {
			return nil, fmt.Errorf("cto models: %w", perr)
		}
		return d.resolveRoleModels(ctx, models), nil
	default:
		// Today's value, as a one-entry list.
		if harness == "" {
			harness = "opencode"
		}
		model := activeModel
		if model == "" {
			model = perHarness.of(harness)
		}
		return d.resolveRoleModels(ctx, []protocol.RoleModel{{Harness: harness, Model: model}}), nil
	}
}

// roleModelsFromSetting reads one role's list from the settings recipe and
// resolves an entry that names no model.
func (d *Daemon) roleModelsFromSetting(ctx context.Context, role string) ([]protocol.RoleModel, error) {
	key := protocol.RoleModelsKey(role)
	if key == "" {
		return nil, fmt.Errorf("unknown role %q", role)
	}
	models, err := protocol.ParseRoleModels(d.SettingsSnapshot().String(key, settings.Where{}))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", key, err)
	}
	return d.resolveRoleModels(ctx, models), nil
}

// resolveRoleModels fills each entry's model and provider so the gate checks
// the provider the start will really draw on. An entry that names no model
// uses the harness's own default, read live, as the CTO did before.
func (d *Daemon) resolveRoleModels(ctx context.Context, models []protocol.RoleModel) []protocol.RoleModel {
	out := make([]protocol.RoleModel, 0, len(models))
	byHarness := map[string][]string{}
	for _, m := range models {
		if m.IsZero() {
			continue
		}
		if m.Model == "" {
			live, ok := byHarness[m.Harness]
			if !ok {
				live, _ = d.readHarnessModels(ctx, m.Harness)
				byHarness[m.Harness] = live
			}
			m.Model = defaultRoleModel(m.Harness, live)
		}
		if m.Provider == "" && m.Model != "" {
			m.Provider = protocol.ProfileProvider(m.Harness, m.Model)
		}
		out = append(out, m)
	}
	return out
}

// defaultRoleModel is a harness's own default model: the queries the CTO used
// for OpenCode, the usual opus for Claude, else the first model listed.
func defaultRoleModel(harness string, live []string) string {
	if len(live) == 0 {
		return ""
	}
	queries := []string(nil)
	switch harness {
	case "opencode":
		queries = []string{"gpt 6.1", "opus 5.5", "deepseek v4 pro"}
	case "claude":
		queries = []string{"opus"}
	}
	for _, q := range queries {
		if model, err := protocol.ResolveModel(q, live, nil, nil); err == nil {
			return model
		}
	}
	return live[0]
}

// saveCTORoleModels writes the ordered list and the current choice. The
// per-harness columns keep the model of each harness runtime.
func (d *Daemon) saveCTORoleModels(models []protocol.RoleModel, harness, model string) error {
	raw := protocol.FormatRoleModels(models)
	_, err := d.st.db.Exec(`UPDATE cto SET models=?, active_harness=?, active_model=?, opencode_model=CASE WHEN ?='opencode' THEN ? ELSE opencode_model END, claude_model=CASE WHEN ?='claude' THEN ? ELSE claude_model END, codex_model=CASE WHEN ?='codex' THEN ? ELSE codex_model END WHERE id=1`,
		raw, harness, model, harness, model, harness, model, harness, model)
	return err
}

// writeCTOModelsSetting stores the CTO's ordered list as the network setting,
// so the value the owner reads in Settings names the CTO that runs now. Only a
// harness switch writes it: the other edits change the local list only.
func (d *Daemon) writeCTOModelsSetting(ctx context.Context, models []protocol.RoleModel) error {
	// A network setting write names the value it replaces. Read first, so a
	// change made since the daemon's last snapshot is not overwritten.
	raw, err := d.call(ctx, "settings.snapshot", nil)
	if err != nil {
		return err
	}
	if err = d.acceptSettingsSnapshot(raw, false); err != nil {
		return err
	}
	value, err := json.Marshal(protocol.FormatRoleModels(models))
	if err != nil {
		return err
	}
	change := protocol.SettingsChange{
		Key: protocol.RoleModelsKey(protocol.RoleCTO), Level: "network", Scope: "network", Value: value,
	}
	for _, v := range d.SettingsSnapshot().Values {
		if v.Key == change.Key && v.Level == change.Level && v.Scope == change.Scope && v.Item == "" {
			change.Expect = v.Value
			break
		}
	}
	if _, err = d.call(ctx, "settings.write", protocol.SettingsWrite{
		Changes: []protocol.SettingsChange{change},
		Reason:  "Record the CTO harness switch",
		By:      "owner",
	}); err != nil {
		return err
	}
	raw, err = d.call(ctx, "settings.snapshot", nil)
	if err != nil {
		return err
	}
	return d.acceptSettingsSnapshot(raw, false)
}

// ctoPick asks the one gate which CTO model may start. The CTO is a role, so
// it gets the locked checks only (decision 0162).
func (d *Daemon) ctoPick(ctx context.Context, models []protocol.RoleModel, current protocol.RoleModel, resume bool) (protocol.RolePickResult, error) {
	return d.pickRoleOnMachine(ctx, protocol.RoleCTO, "", models, current, resume)
}

// ctoPickForSettings asks the 0162 gate for the CTO using settings as the
// current model and the stored harness conversations for resume. Both
// selectedCTOHarness and ctoRoleSpec(ctx).Pick use it so they pass identical
// inputs to the gate.
func (d *Daemon) ctoPickForSettings(ctx context.Context, settings protocol.CTOSettings) ([]protocol.RoleModel, protocol.RolePickResult, error) {
	models, err := d.ctoRoleModels(ctx)
	if err != nil {
		return nil, protocol.RolePickResult{}, err
	}
	opencodeID, err := d.ctoSession()
	if err != nil {
		return nil, protocol.RolePickResult{}, err
	}
	claudeID, err := d.claudeCTOSession()
	if err != nil {
		return nil, protocol.RolePickResult{}, err
	}
	codexID, err := d.ctoConversation("codex")
	if err != nil {
		return nil, protocol.RolePickResult{}, err
	}
	current := protocol.RoleModel{Harness: settings.Harness, Model: settings.Model}
	pick, err := d.ctoPick(ctx, models, current, opencodeID != "" || claudeID != "" || codexID != "")
	return models, pick, err
}

// ctoOpenCodeRoleSpec is the static CTO roleSpec used where the system prompt
// is fixed at process start (OpenCode's opencode.json, which gets its dynamic
// start block on the first turn via ctoFirstTurn).
func (d *Daemon) ctoOpenCodeRoleSpec() roleSpec {
	return roleSpec{
		Name:          protocol.RoleCTO,
		ErrorLabel:    "the CTO",
		LogPrefix:     "cto",
		MCPProfile:    toolcatalog.RoleCTO,
		AutoMemoryOff: true,
		FullPower:     true,
		InitialPrompt: ctoBrief,
		Skills:        []string{ctoskill.Name},
		Folder:        func() string { return filepath.Join(d.cfg.StateDir, protocol.RoleCTO) },
	}
}

// ctoRoleSpec declares the CTO as a composable role (decision 0203): full
// power (decision 0157), the cto MCP profile, its brief and start block, and
// auto memory off, since its memory is gateway notes the owner sees in the TUI
// (owner decision 2026-11-13). The prompt reads the gateway, so build the spec
// at a launch, not on every check.
func (d *Daemon) ctoRoleSpec(ctx context.Context) roleSpec {
	spec := d.ctoOpenCodeRoleSpec()
	spec.InitialPrompt = d.ctoSystemPrompt(ctx)
	spec.Pick = func(ctx context.Context) (protocol.RolePickResult, error) {
		settings, err := d.ctoSettings(ctx, protocol.CTOSettingsRequest{})
		if err != nil {
			return protocol.RolePickResult{}, err
		}
		_, pick, err := d.ctoPickForSettings(ctx, settings)
		return pick, err
	}
	return spec
}

// ctoClaudeStartInput is the CTO's Claude start: the launch options of its
// roleSpec, under the job name that marks the CTO's background job, with the
// skills of the cto graph node.
func (d *Daemon) ctoClaudeStartInput(ctx context.Context) claudeStartInput {
	j := d.ctoClaudeJob()
	return j.startInput(j.Spec(ctx))
}

// ctoClaudeJob is the CTO's Claude session as a private background job on the
// shared role engine (decision 0203, part 2C.6). Its launch options are
// ctoRoleSpec. Its runtime record is d.claudeCTO under cto.mu, which isCTOPeer
// reads to admit the job's process tree to cto-mcp.
func (d *Daemon) ctoClaudeJob() claudeRoleJob {
	return claudeRoleJob{
		Name: ctoClaudeJobName,
		// The folder also holds the conversation transcript, so it must not move.
		Dir:           filepath.Join(d.cfg.StateDir, protocol.RoleCTO, "claude"),
		Label:         "CTO Claude",
		LogPrefix:     "cto",
		RestartNotice: claudeCTORestartNotice,
		Spec:          d.ctoRoleSpec,
		State:         &d.claudeCTO,
		Mu:            &d.cto.mu,
		Changed:       d.scheduleCTOPresence,
		Monitor: func(ref string, pid int, token string) {
			if ctx := d.ctoCtx; ctx != nil {
				d.goBackground(func() { d.monitorClaudeCTO(ctx, ref, pid, token) })
			}
		},
	}
}

// ctoCodexServer is the CTO's Codex session as a private app server on the
// shared role engine (decision 0203, part 2C.7). Its launch options are
// ctoRoleSpec. Its runtime record is d.codexCTO under cto.mu, whose pid
// isCTOPeer reads to admit the server's process tree to cto-mcp. Its thread
// is the CTO's stored Codex conversation.
func (d *Daemon) ctoCodexServer() codexRoleServer {
	return codexRoleServer{
		Dir:       d.codexCTODir(),
		Label:     "CTO Codex",
		LogPrefix: "cto",
		Spec:      d.ctoRoleSpec,
		State:     &d.codexCTO,
		Mu:        &d.cto.mu,
		Thread: codexRoleThread{
			Stored:  func() (string, error) { return d.ctoConversation("codex") },
			Started: d.recordCodexCTOThread,
			Loaded:  d.recordCodexCTOModelFromAnswer,
		},
		Note:    d.codexCTONote,
		Answer:  d.codexCTOAnswer,
		Changed: d.scheduleCTOPresence,
	}
}

// ctoOpenCodeServer is the CTO's OpenCode session as a private server on the
// shared role engine (decision 0203, part 2C.7). Its launch options are
// ctoOpenCodeRoleSpec, since OpenCode reads them when the server starts. Its
// runtime record is d.cto under cto.mu, whose pid isCTOPeer reads to admit
// the server's process tree to cto-mcp.
func (d *Daemon) ctoOpenCodeServer() openCodeRoleServer {
	return openCodeRoleServer{
		Label:     "CTO OpenCode",
		LogPrefix: "cto",
		Spec:      d.ctoOpenCodeRoleSpec,
		State:     &d.cto.openCodeRoleRuntime,
		Mu:        &d.cto.mu,
		Ready:     d.checkOpenCodeCTOAgentAt,
		Cleared:   d.cto.forgetConversationLocked,
		Started:   d.startCTOCompactionLoop,
		Changed:   d.scheduleCTOPresence,
	}
}
