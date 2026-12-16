package gateway

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"sort"

	dbsettings "github.com/niparis/agent-net/internal/db/settings"
	"github.com/niparis/agent-net/internal/org"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

type SettingsChange = protocol.SettingsChange
type SettingsResult struct {
	Revision int64 `json:"revision"`
	changed  bool
}
type settingAddress struct{ key, level, scope, item string }

func address(c SettingsChange) settingAddress { return settingAddress{c.Key, c.Level, c.Scope, c.Item} }

// settingsNotify runs only after commit. The hook is installed by the gateway.
func (s *Store) settingsNotify() {
	s.pickerSettingsChanged()
	s.settingsHookMu.RLock()
	hook := s.settingsHook
	s.settingsHookMu.RUnlock()
	if hook != nil {
		hook()
	}
}

func (s *Store) refreshDeliveryTasks() {
	if err := s.backfillDeliveryTasks(); err != nil {
		s.logf("delivery task refresh", "err", err)
	}
}

// Changes to settings and their context share one revision.
func bumpSettingsRevision(tx *sql.Tx) error { return org.BumpSettingsRevision(tx) }

// settingsTables are the tables settingsSnapshotTx reads. Keep it equal to the
// queries there: the topic versions and the check of the recorded reads use it.
var settingsTables = []string{"gateway_state", "setting_values", "charter_values", "graph_edges",
	"repos.id", "repos.lead_agent_id", "agents.id"}

// SettingsSnapshot reads all settings. The read is kept until something it
// read is written, and each caller gets a copy.
func (s *Store) SettingsSnapshot() (settings.Snapshot, error) {
	return s.settingsSnapshotCtx(context.Background())
}

// settingsSnapshotCtx is SettingsSnapshot inside a read that ctx records.
func (s *Store) settingsSnapshotCtx(ctx context.Context) (settings.Snapshot, error) {
	v, err := s.readRecorded(ctx, "settings", false, func(ctx context.Context) (any, error) { return s.settingsSnapshotRead(ctx) })
	if err != nil {
		return settings.Snapshot{}, err
	}
	return copyOf(v.(settings.Snapshot)), nil
}

func (s *Store) settingsSnapshotRead(ctx context.Context) (settings.Snapshot, error) {
	tx, err := s.db.BeginReadContext(ctx)
	if err != nil {
		return settings.Snapshot{}, err
	}
	defer tx.Rollback()
	return s.settingsSnapshotTx(tx)
}

func settingsSnapshotTx(tx *sql.Tx) (settings.Snapshot, error) {
	return (&Store{}).settingsSnapshotTx(tx)
}

func (s *Store) settingsSnapshotTx(tx *sql.Tx) (settings.Snapshot, error) {
	out := settings.Snapshot{DeliveryCutover: true, DeliveryPipelineCutover: true, WorkerSandboxCutover: true, Recipe: settings.RecipeHash(), Values: []settings.Value{}}
	var err error
	if out.Revision, err = org.SettingsRevision(tx); err != nil {
		return out, err
	}
	ctx := context.Background()
	q := dbsettings.New(tx)
	values, err := q.SettingValues(ctx)
	if err != nil {
		return out, err
	}
	for _, r := range values {
		out.Values = append(out.Values, settings.Value{Key: r.Key, Level: r.Level, Scope: r.Scope, Item: r.Item, Value: json.RawMessage(r.Value)})
	}
	// A reader on a machine has no graph: carry the repo's agent so the agent
	// level resolves without a round trip.
	out.RepoAgents = map[string]string{}
	if s.repoFolded.Load() {
		leads, err := q.FoldedRepoLeads(ctx)
		if err != nil {
			return out, err
		}
		for _, r := range leads {
			out.RepoAgents[r.ID] = r.LeadAgentID
		}
	} else {
		rs, err := repoSchemaOf(tx)
		if err != nil {
			return settings.Snapshot{}, err
		}
		if out.RepoAgents, err = dbsettings.RepoLeadsBy(ctx, tx, rs.Lead("repos.id")); err != nil {
			return out, err
		}
	}
	edges, err := q.DeliveryGraphEdges(ctx)
	if err != nil {
		return out, err
	}
	for _, e := range edges {
		a := settings.DeliveryAssignment{Project: e.Target, Kind: e.Kind, Node: e.Source}
		ref := protocol.DeliveryEdgeRef(a.Kind)
		a.Step, a.For, a.AfterMerge = ref.Step, ref.For, ref.AfterMerge
		out.DeliveryAssignments = append(out.DeliveryAssignments, a)
	}
	return out, nil
}

func settingsActor(actor string) bool { return org.SettingsActor(actor) }

func actorAllowed(actor, kind string) bool { return org.ActorAllowed(actor, kind) }

// ValidateSettings checks a batch against current state without committing it.
func (s *Store) ValidateSettings(changes []SettingsChange, actor string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = s.writeSettingsTx(tx, changes, actor)
	return err
}
func (s *Store) WriteSettings(changes []SettingsChange, actor, _ string) (SettingsResult, error) {
	return s.writeSettings(changes, actor)
}
func (s *Store) writeSettings(changes []SettingsChange, actor string) (result SettingsResult, err error) {
	tx, err := s.db.Begin()
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	result, err = s.writeSettingsTx(tx, changes, actor)
	if err != nil {
		return result, err
	}
	if err = tx.Commit(); err != nil {
		return result, err
	}
	if result.changed {
		s.settingsNotify()
	}
	return result, nil
}
func (s *Store) writeSettingsTx(tx *sql.Tx, changes []SettingsChange, actor string) (SettingsResult, error) {
	before, err := settingsSnapshotTx(tx)
	if err != nil {
		return SettingsResult{}, err
	}
	result := SettingsResult{Revision: before.Revision}
	ctx := context.Background()
	q := dbsettings.New(tx)
	changes = append([]SettingsChange(nil), changes...)
	recipe := settings.Standard()
	current := map[settingAddress]json.RawMessage{}
	for _, v := range before.Values {
		current[settingAddress{v.Key, v.Level, v.Scope, v.Item}] = v.Value
	}
	staged := map[settingAddress]json.RawMessage{}
	for k, v := range current {
		staged[k] = v
	}
	seen := map[settingAddress]bool{}
	for _, c := range changes {
		d, ok := recipe.Definition(c.Key)
		if !ok {
			return result, reject("unknown setting %s", c.Key)
		}
		if !actorAllowed(actor, d.Kind) {
			return result, reject("%s cannot change %s", actor, d.Kind)
		}
		if d.OwnerOnly() && actor != "owner" && actor != protocol.CTOOwnerWordsActor {
			return result, reject("only the owner can change %s. The CTO quotes the owner in owner_words", c.Key)
		}
		if c.Item != "" || (c.Level != "network" && c.Level != "repo" && c.Level != "agent" && c.Level != "machine") || !hasLevel(d.Levels, c.Level) || (c.Level == "network" && c.Scope != "network") || (c.Level != "network" && c.Scope == "") {
			return result, reject("invalid setting address")
		}
		if c.Level == "agent" {
			exists, err := q.AgentLiveCount(ctx, c.Scope)
			if err != nil {
				return result, err
			}
			if exists == 0 {
				return result, reject("unknown agent %s", c.Scope)
			}
		}
		if c.Level == "machine" {
			exists, err := q.NodeLiveCount(ctx, c.Scope)
			if err != nil {
				return result, err
			}
			if exists == 0 {
				return result, reject("unknown machine %s", c.Scope)
			}
		}
		a := address(c)
		if seen[a] {
			return result, reject("duplicate setting address")
		}
		seen[a] = true
		old := current[a]
		var expect json.RawMessage
		if c.Expect != nil && !bytes.Equal(bytes.TrimSpace(c.Expect), []byte("null")) {
			expect, err = d.CodecExpected(c.Expect)
			if err != nil {
				// A broken legacy value can still be compared and repaired,
				// but only by a writer that saw its exact stored bytes.
				if !json.Valid(c.Expect) || !bytes.Equal(old, c.Expect) {
					return result, reject("invalid expected value: %v", err)
				}
				expect = c.Expect
			}
		}
		if !bytes.Equal(old, expect) {
			currentValue := string(old)
			if old == nil {
				currentValue = "not set"
			}
			return result, reject("setting %s at %s %s changed (current %s)", c.Key, c.Level, c.Scope, currentValue)
		}
		if c.Delete {
			if c.Value != nil {
				return result, reject("delete with value")
			}
			delete(staged, a)
		} else {
			if c.Value == nil {
				return result, reject("value required")
			}
			v, e := d.Codec(c.Value)
			if e != nil {
				return result, reject("invalid value: %v", e)
			}
			staged[a] = v
		}
	}
	all := map[settingAddress]bool{}
	for a := range staged {
		all[a] = true
	}
	for a := range current {
		all[a] = true
	}
	var changed []settingAddress
	for a := range all {
		if !bytes.Equal(staged[a], current[a]) {
			changed = append(changed, a)
		}
	}
	if len(changed) == 0 {
		return result, nil
	}
	sort.Slice(changed, func(i, j int) bool {
		a, b := changed[i], changed[j]
		if a.key != b.key {
			return a.key < b.key
		}
		if a.level != b.level {
			return a.level < b.level
		}
		return a.scope < b.scope
	})
	if err = org.BumpSettingsRevision(tx); err != nil {
		return result, err
	}
	if result.Revision, err = org.SettingsRevision(tx); err != nil {
		return result, err
	}
	result.changed = true
	for _, a := range changed {
		newval := staged[a]
		if newval == nil {
			err = q.DeleteSettingValue(ctx, dbsettings.DeleteSettingValueParams{Key: a.key, Level: a.level, Scope: a.scope, Item: a.item})
		} else {
			err = q.UpsertSettingValue(ctx, dbsettings.UpsertSettingValueParams{Key: a.key, Level: a.level, Scope: a.scope, Item: a.item, Value: string(newval), Revision: result.Revision})
		}
		if err != nil {
			return result, err
		}

	}
	return result, nil
}

func hasLevel(levels []string, level string) bool {
	for _, l := range levels {
		if l == level {
			return true
		}
	}
	return false
}
