package gateway

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"sort"
	"strings"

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

type settingGraphChange struct {
	address settingAddress
	edge    protocol.Edge
}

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

// deliverySettingsChanged queues approvals that become ready under a new
// delivery rule. The settings commit has already succeeded, so a queue error
// is logged and retried when the gateway starts.
func (s *Store) deliverySettingsChanged(changes []SettingsChange) {
	for _, c := range changes {
		if settings.DeliveryCanonicalKey(c.Key) != "" || strings.HasPrefix(c.Key, "delivery.pipeline.") {
			s.refreshDeliveryTasks()
			return
		}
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
// queries there (see readThrough).
var settingsTables = []string{"gateway_state", "setting_values", "charter_values", "graph_edges",
	"repos.id", "repos.lead_agent_id", "agents.id"}

// SettingsSnapshot reads all settings. The read is kept until one of
// settingsTables is written, and each caller gets a copy.
func (s *Store) SettingsSnapshot() (settings.Snapshot, error) {
	v, err := s.readThrough("settings", settingsTables, false, func() (any, error) { return s.settingsSnapshotRead() })
	if err != nil {
		return settings.Snapshot{}, err
	}
	return copyOf(v.(settings.Snapshot)), nil
}

func (s *Store) settingsSnapshotRead() (settings.Snapshot, error) {
	tx, err := s.db.BeginRead()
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
	out := settings.Snapshot{DeliveryCutover: true, DeliveryPipelineCutover: true, WorkerSandboxCutover: true, Recipe: settings.RecipeHash(), Values: []settings.Value{}, Maturity: map[string]string{}}
	var err error
	if out.Revision, err = org.SettingsRevision(tx); err != nil {
		return out, err
	}
	rows, err := tx.Query(`SELECT key,level,scope,item,value FROM setting_values ORDER BY key,level,scope,item`)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var v settings.Value
		var b string
		if err = rows.Scan(&v.Key, &v.Level, &v.Scope, &v.Item, &b); err != nil {
			rows.Close()
			return out, err
		}
		v.Value = json.RawMessage(b)
		out.Values = append(out.Values, v)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return out, err
	}
	// Older daemons know the shorthand keys only. These wire values are a
	// projection of the pipeline rows, never another stored rule.
	for _, v := range append([]settings.Value(nil), out.Values...) {
		if alias := settings.DeliveryShorthandKey(v.Key); alias != "" {
			value, err := settings.DeliveryShorthandValue(alias, v.Value)
			if err == nil {
				out.Values = append(out.Values, settings.Value{Key: alias, Level: v.Level, Scope: v.Scope, Item: v.Item, Value: value})
			}
		}
	}
	rows, err = tx.Query(`SELECT scope,value FROM charter_values WHERE level='repo' AND attr='maturity' ORDER BY scope`)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var node, m string
		if err = rows.Scan(&node, &m); err != nil {
			rows.Close()
			return out, err
		}
		out.Maturity[node] = m
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return out, err
	}
	// A reader on a machine has no graph: carry the repo's agent so the agent
	// level resolves without a round trip.
	out.RepoAgents = map[string]string{}
	repoLeadQ := `SELECT id, COALESCE(lead_agent_id,'') FROM repos WHERE COALESCE(lead_agent_id,'')<>'' ORDER BY id`
	if !s.repoFolded.Load() {
		rs, err := repoSchemaOf(tx)
		if err != nil {
			return settings.Snapshot{}, err
		}
		repoLeadQ = `SELECT id, ` + rs.Lead("repos.id") + ` FROM repos WHERE ` + rs.Lead("repos.id") + `<>'' ORDER BY id`
	}
	rows, err = tx.Query(repoLeadQ)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var repo, agent string
		if err = rows.Scan(&repo, &agent); err != nil {
			rows.Close()
			return out, err
		}
		out.RepoAgents[repo] = agent
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return out, err
	}
	rows, err = tx.Query(`SELECT target,kind,source FROM graph_edges WHERE kind IN ('accepts','reviews','tests','tests_after_merge','approves','approves_deploy','merges','releases','deploys','delivery_deploys','verifies') ORDER BY target,kind,source`)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var a settings.DeliveryAssignment
		if err = rows.Scan(&a.Project, &a.Kind, &a.Node); err != nil {
			rows.Close()
			return out, err
		}
		ref := protocol.DeliveryEdgeRef(a.Kind)
		a.Step, a.For, a.AfterMerge = ref.Step, ref.For, ref.AfterMerge
		out.DeliveryAssignments = append(out.DeliveryAssignments, a)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return out, err
	}
	// Older daemons cannot express a node approver. Project the resulting
	// shorthand to them, using the stricter owner rule for custom approvers.
	for _, a := range out.DeliveryAssignments {
		alias, fallback := "", ""
		switch a.Kind {
		case "approves":
			alias, fallback = "delivery.merge_authority", "ask"
		case "approves_deploy":
			alias, fallback = "delivery.deploy_rule", "owner"
		default:
			continue
		}
		value := out.String(alias, settings.Where{Repo: a.Project})
		if value == "custom" {
			value = fallback
		}
		encoded, _ := json.Marshal(value)
		found := false
		for i := range out.Values {
			v := &out.Values[i]
			if v.Key == alias && v.Level == "repo" && v.Scope == a.Project && v.Item == "" {
				v.Value = encoded
				found = true
			}
		}
		if !found {
			out.Values = append(out.Values, settings.Value{Key: alias, Level: "repo", Scope: a.Project, Value: encoded})
		}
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
		s.deliverySettingsChanged(changes)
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
	changes = append([]SettingsChange(nil), changes...)
	aliases := map[settingAddress]string{}
	for i := range changes {
		c := &changes[i]
		canonical := settings.DeliveryCanonicalKey(c.Key)
		if canonical == "" {
			continue
		}
		if c.Value != nil {
			c.Value, err = settings.DeliveryCanonicalValue(c.Key, c.Value)
			if err != nil {
				return result, reject("invalid value: %v", err)
			}
		}
		if c.Expect != nil && !bytes.Equal(bytes.TrimSpace(c.Expect), []byte("null")) {
			expected := c.Expect
			c.Expect, err = settings.DeliveryCanonicalValue(c.Key, expected)
			if err != nil {
				// Invalid migrated values can be repaired only by a writer
				// that named their exact stored bytes.
				matched := false
				for _, v := range before.Values {
					if v.Key == canonical && v.Level == c.Level && v.Scope == c.Scope && v.Item == c.Item && bytes.Equal(v.Value, expected) {
						matched = true
						break
					}
				}
				if !matched {
					return result, reject("invalid expected shorthand: %v", err)
				}
				c.Expect = expected
			}
		}
		alias := c.Key
		c.Key = canonical
		aliases[address(*c)] = alias
	}
	recipe := settings.Standard()
	current := map[settingAddress]json.RawMessage{}
	for _, v := range before.Values {
		if settings.DeliveryCanonicalKey(v.Key) != "" {
			continue
		}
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
			var exists int
			if err := tx.QueryRow(`SELECT COUNT(*) FROM agents WHERE id=? AND tombstone=0`, c.Scope).Scan(&exists); err != nil {
				return result, err
			}
			if exists == 0 {
				return result, reject("unknown agent %s", c.Scope)
			}
		}
		if c.Level == "machine" {
			var exists int
			if err := tx.QueryRow(`SELECT COUNT(*) FROM nodes WHERE id=? AND removed=0`, c.Scope).Scan(&exists); err != nil {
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
			} else if alias := aliases[a]; alias != "" {
				if shorthand, err := settings.DeliveryShorthandValue(alias, old); err == nil {
					currentValue = string(shorthand)
				}
			}
			name := c.Key
			if alias := aliases[a]; alias != "" {
				name = alias
			}
			return result, reject("setting %s at %s %s changed (current %s)", name, c.Level, c.Scope, currentValue)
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
	var graphChanges []settingGraphChange
	for _, c := range changes {
		alias := aliases[address(c)]
		if c.Level != "repo" || (alias != "delivery.merge_authority" && alias != "delivery.deploy_rule") {
			continue
		}
		// Preserve explicit assignments when the underlying approver rule is unchanged.
		oldRule, oldErr := before.Resolve(c.Key, settings.Where{Repo: c.Scope})
		newSnap := settings.Snapshot{Maturity: before.Maturity, DeliveryPipelineCutover: true}
		for a, v := range staged {
			newSnap.Values = append(newSnap.Values, settings.Value{Key: a.key, Level: a.level, Scope: a.scope, Item: a.item, Value: v})
		}
		newRule, newErr := newSnap.Resolve(c.Key, settings.Where{Repo: c.Scope})
		kind := "approves"
		if alias == "delivery.deploy_rule" {
			kind = "approves_deploy"
		}
		var e protocol.Edge
		e.To, e.Kind = c.Scope, kind
		err := tx.QueryRow(`SELECT source,mode,rule FROM graph_edges WHERE target=? AND kind=?`, c.Scope, kind).Scan(&e.From, &e.Mode, &e.Rule)
		if err != nil && err != sql.ErrNoRows {
			return result, err
		}
		if err == nil && oldErr == nil && newErr == nil && bytes.Equal(oldRule.Value, newRule.Value) {
			if current[address(c)] == nil {
				delete(staged, address(c))
			} else {
				staged[address(c)] = current[address(c)]
			}
			continue
		}
		if err == nil {
			graphChanges = append(graphChanges, settingGraphChange{address: address(c), edge: e})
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
	for _, graph := range graphChanges {
		if !containsAddress(changed, graph.address) {
			changed = append(changed, graph.address)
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
			_, err = tx.Exec(`DELETE FROM setting_values WHERE key=? AND level=? AND scope=? AND item=?`, a.key, a.level, a.scope, a.item)
		} else {
			_, err = tx.Exec(`INSERT INTO setting_values(key,level,scope,item,value,revision) VALUES(?,?,?,?,?,?) ON CONFLICT(key,level,scope,item) DO UPDATE SET value=excluded.value,revision=excluded.revision`, a.key, a.level, a.scope, a.item, string(newval), result.Revision)
		}
		if err != nil {
			return result, err
		}

	}
	for _, graph := range graphChanges {
		e := graph.edge
		old, _ := json.Marshal(e)
		if _, err := tx.Exec(`DELETE FROM graph_edges WHERE source=? AND target=? AND kind=?`, e.From, e.To, e.Kind); err != nil {
			return result, err
		}
		if err := graphRecord(tx, "edge", e.From, e.Kind, string(old), "", actor, s.now().UnixNano()); err != nil {
			return result, err
		}

	}
	return result, nil
}

func containsAddress(all []settingAddress, want settingAddress) bool {
	for _, a := range all {
		if a == want {
			return true
		}
	}
	return false
}
func hasLevel(levels []string, level string) bool {
	for _, l := range levels {
		if l == level {
			return true
		}
	}
	return false
}
