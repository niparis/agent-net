package daemon

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/niparis/agent-net/internal/integrations"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

func (d *Daemon) ctoSettings(ctx context.Context, in protocol.CTOSettingsRequest) (protocol.CTOSettings, error) {
	c, ok := d.integrationsClient()
	if !ok {
		return protocol.CTOSettings{}, errNotConnected
	}
	remote, err := readRemoteCTOSettings(ctx, c)
	if err != nil {
		return protocol.CTOSettings{}, err
	}
	if remote.Harness == "" {
		remote.Harness = "claude"
	}
	remote.Title = protocol.CTOTitleOrDefault(remote.Title)
	title := remote.Title
	if in.Title != nil {
		normalized, err := protocol.NormalizeCTOTitle(*in.Title)
		if err != nil {
			return protocol.CTOSettings{}, err
		}
		title = protocol.CTOTitleOrDefault(normalized)
	}
	if err := d.migrateCTOModelSettings(remote); err != nil {
		return protocol.CTOSettings{}, err
	}
	perHarness, harness, err := d.localCTOModelSettings()
	if err != nil {
		return protocol.CTOSettings{}, err
	}
	models, err := d.ctoRoleModels(ctx)
	if err != nil {
		return protocol.CTOSettings{}, err
	}
	previousHarness := harness
	if in.Harness != nil {
		if err := protocol.CheckCTOHarness(*in.Harness); err != nil {
			return protocol.CTOSettings{}, err
		}
		harness = *in.Harness
	}
	if in.Models != nil {
		models = *in.Models
		if err := checkCTOModelList(models); err != nil {
			return protocol.CTOSettings{}, err
		}
		if len(models) > 0 {
			harness = models[0].Harness
		}
	}
	switched := in.Harness != nil && previousHarness != harness
	if in.Model != nil || in.Harness != nil {
		// The form changes the current choice, which is the first entry. The
		// rest of the ordered list is kept, so a fallback survives an edit.
		if len(models) == 0 {
			models = []protocol.RoleModel{{Harness: harness}}
		}
		models[0].Harness = harness
		switch {
		case in.Model != nil:
			models[0].Model = strings.TrimSpace(*in.Model)
		case in.Harness != nil:
			// Switching harness without naming a model keeps the model that
			// harness had, as the per-harness settings did.
			models[0].Model = perHarness.of(harness)
		}
		if models[0].Model == "" && switched {
			// A switch with no model named takes the harness's own default,
			// never the model or provider of the harness it leaves. An edit that
			// keeps the harness keeps an empty model empty. A catalog that cannot
			// be read gives no default, so the model stays empty until the harness
			// reports one (recordCodexCTOModel).
			live, _ := d.readHarnessModels(ctx, harness)
			models[0].Model = defaultRoleModel(harness, live)
		}
		if models[0].Model == "" {
			models[0].Provider = ""
		} else {
			models[0].Provider = protocol.ProfileProvider(harness, models[0].Model)
		}
		perHarness.set(harness, models[0].Model)
	}
	if switched {
		// A switch starts the target harness fresh, as any session starts, with
		// its charter and gateway notes.
		if err := d.setCTOConversation(harness, ""); err != nil {
			return protocol.CTOSettings{}, err
		}
	}

	if in.Model != nil || in.Harness != nil || in.Models != nil {
		model := ""
		if len(models) > 0 {
			model = models[0].Model
		}
		if err := d.saveCTORoleModels(models, harness, model); err != nil {
			return protocol.CTOSettings{}, err
		}
		if switched {
			// The setting the owner reads must name the CTO that runs now
			// (decision 0162), so the switch writes its effective entry first.
			if err := d.writeCTOModelsSetting(ctx, models); err != nil {
				return protocol.CTOSettings{}, fmt.Errorf("record the CTO harness switch in cto.models: %w", err)
			}
		}
	}
	if in.Model != nil || in.Harness != nil || in.Title != nil || in.Models != nil {
		remote.Model = perHarness.of(harness)
		remote.Harness = harness
		remote.ClaudeModel = perHarness.Claude
		remote.CodexModel = perHarness.Codex
		remote.Models = models
		remote.Title = title
		if err := writeRemoteCTOSettings(ctx, c, remote, ownerValuesActor(ctx)); err != nil {
			return protocol.CTOSettings{}, err
		}
	}

	out := remote
	out.Harness = harness
	out.ClaudeModel = perHarness.Claude
	out.CodexModel = perHarness.Codex
	out.Model = perHarness.of(harness)
	if out.Model == "" {
		out.Model = roleModelForHarness(models, harness)
	}
	out.Models = models
	out.Title = title
	return out, nil
}

func readRemoteCTOSettings(ctx context.Context, c integrations.Client) (protocol.CTOSettings, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(c.URL, "/")+"/v1/cto-settings", nil)
	if err != nil {
		return protocol.CTOSettings{}, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return protocol.CTOSettings{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return protocol.CTOSettings{}, fmt.Errorf("gateway answered %s: %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	var out protocol.CTOSettings
	err = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&out)
	return out, err
}

func writeRemoteCTOSettings(ctx context.Context, c integrations.Client, settings protocol.CTOSettings, actor string) error {
	b, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, strings.TrimRight(c.URL, "/")+"/v1/cto-settings", bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(protocol.OwnerActorHeader, actor)
	hc := c.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("gateway answered %s: %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	return nil
}

func (d *Daemon) migrateCTOModelSettings(legacy protocol.CTOSettings) error {
	// The migration rewrites one row once. Every settings read ran it again,
	// and the owner's screens read settings once a second.
	if d.ctoSettingsMigrated.Load() {
		return nil
	}
	if err := d.migrateCTOModelSettingsOnce(legacy); err != nil {
		return err
	}
	d.ctoSettingsMigrated.Store(true)
	return nil
}

func (d *Daemon) migrateCTOModelSettingsOnce(legacy protocol.CTOSettings) error {
	tx, err := d.st.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var migrated int
	err = tx.QueryRow(`SELECT models_migrated FROM cto WHERE id=1`).Scan(&migrated)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if migrated != 0 {
		return tx.Commit()
	}
	model := legacy.Model
	if strings.Contains(model, "/") {
		model = "" // a provider/model name was an OpenCode model
	}
	harness := legacy.Harness
	if protocol.CheckCTOHarness(harness) != nil {
		harness = "claude"
	}
	// The ordered list migrates in the same step (decision 0162). A saved
	// model becomes a one-entry list; a fresh install takes the setting's
	// default list.
	models := protocol.FormatRoleModels(legacy.Models)
	if models == "" && model != "" {
		models = protocol.FormatRoleModels([]protocol.RoleModel{{Harness: harness, Model: model}})
	}
	if models == "" {
		models = d.SettingsSnapshot().String(protocol.RoleModelsKey(protocol.RoleCTO), settings.Where{})
	}
	_, err = tx.Exec(`INSERT INTO cto(id,session_id,active_harness,active_model,claude_model,models,models_migrated)
VALUES(1,'',?,?,?,?,1)
ON CONFLICT(id) DO UPDATE SET active_harness=excluded.active_harness,active_model=excluded.active_model,claude_model=excluded.claude_model,models=excluded.models,models_migrated=1`, harness, model, model, models)
	if err != nil {
		return err
	}
	return tx.Commit()
}

// ctoHarnessModels is the model each CTO harness keeps, so a switch back to a
// harness keeps the model it had.
type ctoHarnessModels struct{ Claude, Codex string }

func (m ctoHarnessModels) of(harness string) string {
	if harness == "codex" {
		return m.Codex
	}
	return m.Claude
}

func (m *ctoHarnessModels) set(harness, model string) {
	if harness == "codex" {
		m.Codex = model
	} else {
		m.Claude = model
	}
}

// checkCTOModelList refuses an OpenCode entry, and a list of Pi entries only,
// with the Pi reason. The
// gate drops a Pi entry from a mixed list with the same reason, and refuses
// other entries this machine cannot run when the CTO starts (decision 0171).
func checkCTOModelList(models []protocol.RoleModel) error {
	if len(ctoEntries(models)) != len(models) {
		return protocol.CheckCTOHarness("opencode")
	}
	for _, m := range models {
		if m.Harness != "pi" {
			return nil
		}
	}
	if len(models) > 0 {
		return errors.New(protocol.PiRoleReason)
	}
	return nil
}

func (d *Daemon) localCTOModelSettings() (models ctoHarnessModels, harness string, err error) {
	var list string
	err = d.st.db.QueryRow(`SELECT claude_model,codex_model,active_harness,models FROM cto WHERE id=1`).Scan(&models.Claude, &models.Codex, &harness, &list)
	if errors.Is(err, sql.ErrNoRows) {
		return ctoHarnessModels{}, "claude", nil
	}
	if err == nil {
		harness = ctoStoredHarness(harness, list)
	}
	return
}

// ctoStoredHarness is the harness of a stored CTO row. A row may name none, or
// OpenCode, which ran the CTO on older installs and is still the column's
// default: it moves to the first harness of its list that runs the CTO, else to
// Claude.
func ctoStoredHarness(stored, list string) string {
	if protocol.CheckCTOHarness(stored) == nil {
		return stored
	}
	models, _ := protocol.ParseRoleModels(list)
	for _, m := range models {
		if protocol.CheckCTOHarness(m.Harness) == nil {
			return m.Harness
		}
	}
	return "claude"
}

// roleModelForHarness is the first list entry for one harness, when the saved
// per-harness model is empty.
func roleModelForHarness(models []protocol.RoleModel, harness string) string {
	for _, m := range models {
		if m.Harness == harness {
			return m.Model
		}
	}
	return ""
}
