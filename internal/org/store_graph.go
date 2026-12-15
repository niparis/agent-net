package org

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"unicode"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

func ValidGraphName(name string) bool {
	if name == "" || len(name) > protocol.ProjectMaxFieldLen || strings.TrimSpace(name) != name {
		return false
	}
	for _, r := range name {
		if !unicode.IsPrint(r) || r == '/' || r == '\\' {
			return false
		}
	}
	return name != "." && name != ".."
}

// GraphKind reports how a bare name resolves in the untyped graph: the CTO, a
// component, or an agent. A component wins over an agent of the same name. An
// agent with no other record is still addressable, but only appears in the
// untyped node list once it has a repo charter, edge, project or session.
func GraphKind(q RowQuerier, name string) (string, error) {
	if name == protocol.CTONodeName {
		return "cto", nil
	}
	// A repo with a charter value or an edge is a node even with no folder or
	// session (it was an explicit row of graph_nodes).
	var exists int
	err := q.QueryRow(`SELECT EXISTS(SELECT 1 FROM projects WHERE name=? UNION ALL SELECT 1 FROM sessions WHERE repo_project=?
 UNION ALL SELECT 1 FROM charter_values WHERE level='repo' AND scope=?
 UNION ALL SELECT 1 FROM graph_edges WHERE (source=? OR target=?) AND kind<>'reports_to')`, name, name, name, name, name).Scan(&exists)
	if err != nil {
		return "", err
	}
	if exists != 0 {
		return "component", nil
	}
	var repo bool
	if err = q.QueryRow(`SELECT EXISTS(SELECT 1 FROM repos WHERE id=? AND `+graphRefGateSQL+`='1' AND archived=0)`, name).Scan(&repo); err != nil {
		return "", err
	}
	if repo {
		return "component", nil
	}
	var agent bool
	if err = q.QueryRow(`SELECT EXISTS(SELECT 1 FROM agents WHERE id=? AND tombstone=0)`, name).Scan(&agent); err != nil {
		return "", err
	}
	if agent {
		return "agent", nil
	}
	return "", reject("unknown node %q", name)
}
func GraphRecord(tx *sql.Tx, typ, node, attr, old, value, actor string, at int64) error {
	switch actor {
	case "owner", "cto", protocol.CTOOwnerWordsActor:
	case "":
		return reject("actor required")
	default:
		return reject("unknown graph actor %q", actor)
	}
	return graphRecordAuthorized(tx, typ, node, attr, old, value, actor, at)
}

func graphRecordAuthorized(tx *sql.Tx, typ, node, attr, old, value, actor string, at int64) error {
	targetKind := ""
	if typ == "agent_charter" {
		targetKind = "agent"
	} else if typ == "charter" {
		targetKind = "repo"
	}
	_, err := tx.Exec(`INSERT INTO graph_history(type,node,attr,old_value,new_value,at,actor,target_kind) VALUES(?,?,?,?,?,?,?,?)`, typ, node, attr, old, value, at, actor, targetKind)
	return err
}

// AddNode adds a named agent identity to the graph. The name is its own id.
func (s *Store) AddNode(name, actor string, validate ...bool) error {
	if s.graphRefsOn.Load() {
		return s.GraphLifecycle("agent.create", protocol.GraphLifecycleRequest{Name: name}, actor, len(validate) > 0 && validate[0])
	}
	if !ValidGraphName(name) {
		return reject("invalid node name")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = GraphKind(tx, name); err == nil {
		return reject("node already exists")
	} else if _, ok := err.(Rejection); !ok {
		return err
	}
	now := s.now().UnixNano()
	if _, err = tx.Exec(`INSERT INTO agents(id,display_name,role,created_at,updated_at,tombstone) VALUES(?,?,'',?,?,0)
 ON CONFLICT(id) DO UPDATE SET tombstone=0, updated_at=excluded.updated_at`, name, name, now, now); err != nil {
		return err
	}
	if err = GraphRecord(tx, "node", name, "", "", "agent", actor, now); err != nil {
		return err
	}
	if len(validate) > 0 && validate[0] {
		return nil
	}
	return tx.Commit()
}

// RemoveNode tombstones a named agent and clears its charters and settings.
func (s *Store) RemoveNode(name, actor string, validate ...bool) error {
	if actor == "cto" {
		return reject("owner approval required")
	}
	if s.graphRefsOn.Load() {
		return s.GraphLifecycle("agent.tombstone", protocol.GraphLifecycleRequest{Ref: &protocol.GraphRef{Kind: "agent", ID: name}}, actor, len(validate) > 0 && validate[0])
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var live bool
	if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM agents WHERE id=? AND tombstone=0)`, name).Scan(&live); err != nil {
		return err
	}
	if !live {
		return reject("unknown agent %q", name)
	}
	var n int
	if err = tx.QueryRow(`SELECT COUNT(*) FROM graph_edges WHERE (source=? OR target=?) AND kind<>'reports_to'`, name, name).Scan(&n); err != nil {
		return err
	}
	if n != 0 {
		return reject("node has edges")
	}
	// Record each removed attribute before deleting it.
	rows, err := tx.Query(`SELECT attr,value FROM charter_values WHERE level='repo' AND scope=?`, name)
	if err != nil {
		return err
	}
	var attributes [][2]string
	for rows.Next() {
		var attr, value string
		if err = rows.Scan(&attr, &value); err != nil {
			rows.Close()
			return err
		}
		attributes = append(attributes, [2]string{attr, value})
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, a := range attributes {
		if err = GraphRecord(tx, "charter", name, a[0], a[1], "", actor, s.now().UnixNano()); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(`DELETE FROM charter_values WHERE level='repo' AND scope=?`, name); err != nil {
		return err
	}
	// Legacy node settings are kept as a downgrade backup.
	settingsChanged, err := s.removeRepoSettingsTx(tx, name, actor)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE repos SET lead_agent_id=NULL WHERE lead_agent_id=?`, name); err != nil {
		return err
	}
	now := s.now().UnixNano()
	if _, err = tx.Exec(`UPDATE agents SET tombstone=1, updated_at=? WHERE id=?`, now, name); err != nil {
		return err
	}
	if err = GraphRecord(tx, "node", name, "", "agent", "", actor, now); err != nil {
		return err
	}
	maturityChanged := false
	for _, a := range attributes {
		if a[0] == "maturity" {
			maturityChanged = true
			if !settingsChanged {
				if err = BumpSettingsRevision(tx); err != nil {
					return err
				}
			}
			break
		}
	}
	if len(validate) > 0 && validate[0] {
		return nil
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if maturityChanged || settingsChanged {
		s.settingsNotify()
	}
	return nil
}

// SetCharter sets or clears one charter attribute, preserving its history.
func (s *Store) SetCharter(node, attr, value, actor string) error {
	return s.charterWrote(s.setCharter(node, attr, value, actor))
}

func (s *Store) setCharter(node, attr, value, actor string) error {
	if on, err := s.GraphRefsEnabled(); err != nil {
		return err
	} else if on {
		kind, err := GraphKind(s.db, node)
		if err != nil {
			if _, ok := err.(Rejection); !ok {
				return err
			}
		} else if kind == "agent" {
			return s.SetAgentCharter(node, attr, value, actor)
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var before int64
	if attr == "maturity" {
		if before, err = SettingsRevision(tx); err != nil {
			return err
		}
	}
	if err = setCharterTx(tx, node, attr, value, actor, s.now().UnixNano()); err != nil {
		return err
	}
	var after int64
	if attr == "maturity" {
		if after, err = SettingsRevision(tx); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if attr == "maturity" && after != before {
		s.refreshDeliveryTasks()
		s.settingsNotify()
	}
	return nil
}

func setCharterTx(tx *sql.Tx, node, attr, value, actor string, now int64) error {
	return setCharterKindTx(tx, node, attr, value, actor, now)
}

func setCharterKindTx(tx *sql.Tx, node, attr, value, actor string, now int64) error {
	value, err := protocol.CleanCharterValue(attr, value)
	if err != nil {
		return reject("%v", err)
	}
	if _, err = GraphKind(tx, node); err != nil {
		return err
	}
	old, err := charterValueTx(tx, "repo", node, attr)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if old == value {
		return nil
	}
	if err = putCharterValueTx(tx, "repo", node, attr, value, actor, now); err != nil {
		return err
	}
	if err := GraphRecord(tx, "charter", node, attr, old, value, actor, now); err != nil {
		return err
	}
	if attr == "maturity" {
		return BumpSettingsRevision(tx)
	}
	return nil
}

// SetNodeSetting sets or clears one node override of the maturity defaults
// (decision 0022). The value is checked against its setting. An empty value
// clears the override. A bare name resolves to the repo of that name first.
func (s *Store) SetNodeSetting(node, setting, value, actor string, validate ...bool) error {
	return s.setNodeSetting(node, "", setting, value, actor, validate...)
}

// SetNodeSettingRef is SetNodeSetting for a typed ref. The ref names the level,
// so a repo and an agent that share a name are two targets.
func (s *Store) SetNodeSettingRef(ref protocol.GraphRef, setting, value, actor string) error {
	if err := ref.Validate(); err != nil {
		return reject("%v", err)
	}
	if ref.Kind != "repo" && ref.Kind != "agent" {
		return reject("node settings take a repo or agent ref")
	}
	return s.setNodeSetting(ref.ID, ref.Kind, setting, value, actor)
}

// setNodeSetting writes a node setting at level repo or agent. An empty level
// resolves the name: a repo of that name wins, else an agent with that id.
func (s *Store) setNodeSetting(node, level, setting, value, actor string, validate ...bool) error {
	// The loop prompt is free text; every other setting is a lower-case word.
	if value = strings.TrimSpace(value); setting != protocol.SettingLoopPrompt && setting != protocol.SettingLoopPlan {
		value = strings.ToLower(value)
	}
	if err := protocol.ValidateNodeSetting(setting, value); err != nil {
		return reject("%v", err)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	targetLevel, err := settingLevel(tx, node, level)
	if err != nil {
		return err
	}
	if key, moved := deliveryNodeKeys[setting]; moved {
		storedKey := key
		if canonical := settings.DeliveryCanonicalKey(key); canonical != "" {
			storedKey = canonical
		}
		var prior sql.NullString
		err = tx.QueryRow(`SELECT value FROM setting_values WHERE key=? AND level=? AND scope=? AND item=''`, storedKey, targetLevel, node).Scan(&prior)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		change := SettingsChange{Key: key, Level: targetLevel, Scope: node}
		if prior.Valid {
			change.Expect = json.RawMessage(prior.String)
			if storedKey != key {
				if shorthand, err := settings.DeliveryShorthandValue(key, change.Expect); err == nil {
					change.Expect = shorthand
				}
			}
		}
		if value == "" {
			change.Delete = true
		} else {
			change.Value, _ = json.Marshal(value)
		}
		result, err := s.writeSettings(tx, []SettingsChange{change}, actor, "node settings adapter", "write", nil)
		if err != nil {
			return err
		}
		if result.Changed && actor == "cto" {
			var old, next string
			if err = tx.QueryRow(`SELECT COALESCE(old_value,''),COALESCE(new_value,'') FROM setting_history WHERE revision=? AND key=? AND level=? AND scope=? ORDER BY seq LIMIT 1`, result.Revision, storedKey, targetLevel, node).Scan(&old, &next); err != nil {
				return err
			}
			if err = GraphRecord(tx, "settings_revision", node, fmt.Sprintf("%s@%d", setting, result.Revision), old, next, actor, s.now().UnixNano()); err != nil {
				return err
			}
		}
		if len(validate) > 0 && validate[0] {
			return nil
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		if result.Changed {
			s.deliverySettingsChanged([]SettingsChange{change})
			s.settingsNotify()
		}
		return nil
	}
	// ValidateNodeSetting accepts only the settings in deliveryNodeKeys, so the
	// branch above handled this one. A name that gets here is not a node setting.
	return reject("unknown node setting %q", setting)
}

// settingLevel is the level a node setting is written at. A repo level must
// name a graph repo and an agent level a live agent. A bare name is the repo of
// that name when one exists, else a live agent with that id.
func settingLevel(tx *sql.Tx, node, level string) (string, error) {
	if level == "repo" {
		_, err := GraphKind(tx, node)
		return "repo", err
	}
	var agentExists bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM agents WHERE id=? AND tombstone=0)`, node).Scan(&agentExists); err != nil {
		return "", err
	}
	if level == "agent" {
		if !agentExists {
			return "", reject("unknown agent %q", node)
		}
		return "agent", nil
	}
	if kind, err := GraphKind(tx, node); err == nil {
		if kind == "agent" {
			return "agent", nil
		}
		return "repo", nil
	} else if !agentExists {
		return "", err
	}
	return "agent", nil
}

// NodeSettings returns a node's overrides, its maturity defaults and the
// effective defaults after the overrides. The node must exist in the graph.
func (s *Store) NodeSettings(node string) (protocol.NodeSettingsResult, error) {
	return s.nodeSettingsAt(node, "")
}

// NodeSettingsRef is NodeSettings for a typed repo or agent ref.
func (s *Store) NodeSettingsRef(ref protocol.GraphRef) (protocol.NodeSettingsResult, error) {
	if ref.Kind != "repo" && ref.Kind != "agent" {
		return protocol.NodeSettingsResult{}, reject("node settings take a repo or agent ref")
	}
	return s.nodeSettingsAt(ref.ID, ref.Kind)
}

// nodeSettingsAt reads at level repo or agent. An empty level looks the name
// up in the graph first, then as an agent id.
func (s *Store) nodeSettingsAt(node, level string) (protocol.NodeSettingsResult, error) {
	out := protocol.NodeSettingsResult{Node: node, Overrides: map[string]string{}}
	g, err := s.Graph()
	if err != nil {
		return out, err
	}
	n := protocol.Node{}
	found := false
	if level != "agent" {
		for _, candidate := range g.Nodes {
			if candidate.Name == node {
				n, found = candidate, true
				break
			}
		}
	}
	if !found && level == "repo" {
		return out, reject("unknown repo %q", node)
	}
	if !found {
		var agentExists bool
		err = s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM agents WHERE id=? AND tombstone=0)`, node).Scan(&agentExists)
		if err != nil {
			return out, err
		}
		if !agentExists {
			return out, reject("unknown node %q", node)
		}
		explicit, err := s.nodeExplicitSettings(node, "agent")
		if err != nil {
			return out, err
		}
		out.Overrides = explicit
		var maturity string
		_ = s.db.QueryRow(`SELECT value FROM charter_values WHERE level='agent' AND scope=? AND attr='maturity'`, node).Scan(&maturity)
		if maturity == "" {
			maturity = protocol.MaturityGrowing
		}
		out.Maturity = maturity
		out.Defaults = protocol.DefaultsForMaturity(maturity)
		out.Effective = protocol.NodeDefaults(maturity, explicit)
		out.Autonomy = protocol.NodeAutonomy(explicit)
		out.WakeOnMessage = protocol.NodeWakeOnMessage(explicit)
		return out, nil
	}
	explicit, err := s.nodeExplicitSettings(node, "repo")
	if err != nil {
		return out, err
	}
	out.Overrides = explicit
	out.Maturity = n.Charter.Maturity
	out.Defaults = protocol.DefaultsForMaturity(n.Charter.Maturity)
	out.Effective = protocol.NodeDefaults(n.Charter.Maturity, n.Settings)
	out.Autonomy = protocol.NodeAutonomy(n.Settings)
	out.WakeOnMessage = protocol.NodeWakeOnMessage(n.Settings)
	return out, nil
}

// CharterHistory lists changes newest first, bounded to 1000 entries.
func (s *Store) CharterHistory(node string, limit int) ([]protocol.CharterChange, error) {
	if on, err := s.GraphRefsEnabled(); err != nil {
		return nil, err
	} else if on {
		kind, err := GraphKind(s.db, node)
		if err != nil {
			if _, ok := err.(Rejection); !ok {
				return nil, err
			}
		} else if kind == "agent" {
			return s.agentCharterHistory(node, limit)
		}
	}
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	rows, err := s.db.Query(`SELECT id,node,attr,old_value,new_value,at,actor FROM graph_history WHERE type='charter' AND node=? ORDER BY id DESC LIMIT ?`, node, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []protocol.CharterChange{}
	for rows.Next() {
		var h protocol.CharterChange
		if err := rows.Scan(&h.ID, &h.Node, &h.Attr, &h.OldValue, &h.NewValue, &h.At, &h.By); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// agentCharterHistory lists a bare agent name's charter changes. A typed ref
// also carries the lifecycle row; a bare name shows the charter only.
func (s *Store) agentCharterHistory(node string, limit int) ([]protocol.CharterChange, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	rows, err := s.db.Query(`SELECT id,node,attr,old_value,new_value,at,actor FROM graph_history WHERE node=? AND type IN ('charter','agent_charter') AND target_kind='agent' ORDER BY id DESC LIMIT ?`, node, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []protocol.CharterChange{}
	for rows.Next() {
		var h protocol.CharterChange
		if err := rows.Scan(&h.ID, &h.Node, &h.Attr, &h.OldValue, &h.NewValue, &h.At, &h.By); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// EdgeHistory lists edge changes touching node (or all edges when node is empty).
func (s *Store) EdgeHistory(node string, limit int) ([]protocol.EdgeChange, error) {
	return s.edgeHistory(node, nil, limit)
}
func (s *Store) edgeHistory(node string, ref *protocol.GraphRef, limit int) ([]protocol.EdgeChange, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	// Filter after decoding so either endpoint can be selected.
	rows, err := s.db.Query(`SELECT id,old_value,new_value,at,actor FROM graph_history WHERE type='edge' ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []protocol.EdgeChange{}
	for rows.Next() {
		var h protocol.EdgeChange
		var old, value string
		if err := rows.Scan(&h.ID, &old, &value, &h.At, &h.By); err != nil {
			return nil, err
		}
		if old != "" {
			h.Old = new(protocol.Edge)
			if err := json.Unmarshal([]byte(old), h.Old); err != nil {
				return nil, err
			}
		}
		if value != "" {
			h.New = new(protocol.Edge)
			if err := json.Unmarshal([]byte(value), h.New); err != nil {
				return nil, err
			}
		}
		e := h.New
		if e == nil {
			e = h.Old
		}
		if e == nil {
			return nil, fmt.Errorf("invalid edge history %d", h.ID)
		}
		match := node == "" || e.From == node || e.To == node
		if ref != nil {
			match = false
			for _, edge := range []*protocol.Edge{h.Old, h.New} {
				if edge == nil {
					continue
				}
				TypedHistoryEdge(edge)
				match = match || protocol.RefMatches(edge.FromRef, ref) || protocol.RefMatches(edge.ToRef, ref)
			}
		}
		if match {
			out = append(out, h)
			if len(out) == limit {
				break
			}
		}
	}
	return out, rows.Err()
}

// GraphUndo checks and reverses a history row in one transaction. The reversal
// is itself recorded, so it can be undone. A stale row cannot overwrite changes.
func (s *Store) GraphUndo(id int64, actor string, validate ...bool) error {
	err := s.GraphUndoQuiet(id, actor, validate...)
	if len(validate) > 0 && validate[0] {
		return err
	}
	return s.charterWrote(err)
}

func (s *Store) GraphUndoQuiet(id int64, actor string, validate ...bool) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var typ, node, attr, old, value, targetKind string
	query := `SELECT id,type,node,attr,old_value,new_value,target_kind FROM graph_history WHERE id=?`
	if id == 0 {
		query = `SELECT id,type,node,attr,old_value,new_value,target_kind FROM graph_history ORDER BY id DESC LIMIT 1`
		err = tx.QueryRow(query).Scan(&id, &typ, &node, &attr, &old, &value, &targetKind)
	} else {
		err = tx.QueryRow(query, id).Scan(&id, &typ, &node, &attr, &old, &value, &targetKind)
	}
	if err != nil {
		return err
	}

	if typ == "settings_revision" {
		i := strings.LastIndex(attr, "@")
		if i < 0 {
			return reject("invalid settings history")
		}
		rev, err := strconv.ParseInt(attr[i+1:], 10, 64)
		if err != nil || rev <= 0 {
			return reject("invalid settings history")
		}
		if len(validate) > 0 && validate[0] {
			return nil
		}
		if err := tx.Rollback(); err != nil {
			return err
		}
		result, err := s.undoSettings(rev, actor)
		if err != nil {
			return err
		}
		if result.Changed {
			_, err = s.db.Exec(`INSERT INTO graph_history(type,node,attr,old_value,new_value,at,actor,target_kind) VALUES('settings_revision',?,?,?,?,?,?,?)`, node, fmt.Sprintf("%s@%d", attr[:i], result.Revision), value, old, s.now().UnixNano(), actor, targetKind)
		}
		return err
	}
	if typ == "charter" && targetKind == "agent" && s.graphRefsOn.Load() {
		typ = "agent_charter"
	}
	now := s.now().UnixNano()
	switch typ {
	case "level_charter":
		if !ActorAllowed(actor, "rule") {
			return reject("only the owner or CTO may undo inherited charters")
		}
		level, key, ok := strings.Cut(attr, ":")
		if !ok {
			return reject("invalid charter history")
		}
		if _, err = protocol.CleanCharterValue(key, old); err != nil {
			return err
		}
		var current string
		err = tx.QueryRow(`SELECT value FROM charter_values WHERE level=? AND scope=? AND attr=?`, level, node, key).Scan(&current)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if current != value {
			return reject("value changed since that history entry")
		}
		if old == "" {
			_, err = tx.Exec(`DELETE FROM charter_values WHERE level=? AND scope=? AND attr=?`, level, node, key)
		} else {
			_, err = tx.Exec(`INSERT INTO charter_values VALUES(?,?,?,?,?,?) ON CONFLICT(level,scope,attr) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at,updated_by=excluded.updated_by`, level, node, key, old, now, actor)
		}
	case "scope":
		if err := undoScopeTx(tx, node, attr, old, value, actor, now); err != nil {
			return err
		}
		if len(validate) > 0 && validate[0] {
			return nil
		}
		return tx.Commit()
	case "lead":
		if !ActorAllowed(actor, "rule") {
			return reject("only the owner or CTO may set a lead")
		}
		if targetKind == "agent" {
			return reject("a lead session pin is not undone; pin another session with lead_set")
		}
		var current sql.NullString
		var lead any
		if old != "" {
			if err = LiveAgentTx(tx, old); err != nil {
				return err
			}
			if err = RefuseBotLead(tx, old); err != nil {
				return err
			}
			lead = old
		}
		switch targetKind {
		case "repo":
			err = tx.QueryRow(`SELECT `+repoTopAgentExpr+` FROM repos WHERE id=? AND archived=0`, node).Scan(&current)
			if err != nil {
				return err
			}
			if current.String != value {
				return reject("lead changed since that history entry")
			}
			_, err = tx.Exec(`UPDATE repos SET lead_agent_id=? WHERE id=?`, StoredLead(lead), node)
		default:
			return reject("invalid lead history")
		}
		if err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO graph_history(type,node,attr,old_value,new_value,at,actor,target_kind) VALUES('lead',?,'lead',?,?,?,?,?)`, node, value, old, now, actor, targetKind); err != nil {
			return err
		}
		if len(validate) > 0 && validate[0] {
			return nil
		}
		return tx.Commit()
	case "lifecycle":
		if err = s.RequireGraphRefs(); err != nil {
			return err
		}
		if err = setLifecycleTx(tx, targetKind, node, value, old, actor, now); err != nil {
			return err
		}
		if len(validate) > 0 && validate[0] {
			return nil
		}
		return tx.Commit()
	case "agent_charter":
		var current string
		current, err = charterValueTx(tx, "agent", node, attr)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if current != value {
			return reject("value changed since that history entry")
		}
		if err = setAgentCharterTx(tx, node, attr, old, actor, now); err != nil {
			return err
		}
		if len(validate) > 0 && validate[0] {
			return nil
		}
		return tx.Commit()
	case "charter":
		if _, err = protocol.CleanCharterValue(attr, old); err != nil {
			return err
		}
		var current string
		current, err = charterValueTx(tx, "repo", node, attr)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if current != value {
			return reject("value changed since that history entry")
		}
		if _, err = GraphKind(tx, node); err != nil {
			return err
		}
		err = putCharterValueTx(tx, "repo", node, attr, old, actor, now)
	case "setting":
		if _, moved := deliveryNodeKeys[attr]; moved {
			return reject("%s moved to settings; use settings history to undo", attr)
		}
		// A setting of an older version, kept in setting_values under
		// node_setting.<name> by the gateway state migration of v0.5.
		var raw, current string
		err = tx.QueryRow(`SELECT value FROM setting_values WHERE key=? AND level='repo' AND scope=? AND item=''`, LegacyNodeSettingKey(attr), node).Scan(&raw)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if err == nil {
			if err = json.Unmarshal([]byte(raw), &current); err != nil {
				return err
			}
		}
		if current != value {
			return reject("value changed since that history entry")
		}
		if _, err = GraphKind(tx, node); err != nil {
			return err
		}
		if old == "" {
			_, err = tx.Exec(`DELETE FROM setting_values WHERE key=? AND level='repo' AND scope=? AND item=''`, LegacyNodeSettingKey(attr), node)
		} else {
			b, _ := json.Marshal(old)
			_, err = tx.Exec(`INSERT INTO setting_values(key,level,scope,item,value,revision) VALUES(?,'repo',?,'',?,0) ON CONFLICT(key,level,scope,item) DO UPDATE SET value=excluded.value`, LegacyNodeSettingKey(attr), node, string(b))
		}
	case "edge":
		var e protocol.Edge
		data := value
		if data == "" {
			data = old
		}
		if err = json.Unmarshal([]byte(data), &e); err != nil {
			return err
		}
		if protocol.DeliveryEdgeStep(e.Kind) != "" && !ActorAllowed(actor, "rule") {
			return reject("only the owner may change delivery step owners")
		}
		var current protocol.Edge
		current.From, current.To, current.Kind = e.From, e.To, e.Kind
		err = tx.QueryRow(`SELECT mode,rule FROM graph_edges WHERE source=? AND target=? AND kind=?`, e.From, e.To, e.Kind).Scan(&current.Mode, &current.Rule)
		actual := ""
		if err == nil {
			b, _ := json.Marshal(current)
			actual = string(b)
		} else if err != sql.ErrNoRows {
			return err
		}
		if actual != value {
			return reject("edge changed since that history entry")
		}
		if old == "" {
			_, err = tx.Exec(`DELETE FROM graph_edges WHERE source=? AND target=? AND kind=?`, e.From, e.To, e.Kind)
		} else {
			if err = json.Unmarshal([]byte(old), &e); err != nil {
				return err
			}
			if e.Kind == protocol.EdgeReportsTo {
				return reject(ReportsToRefusal)
			}
			if protocol.DeliveryEdgeStep(e.Kind) != "" && e.Kind != "deploys" {
				var count int
				if err = tx.QueryRow(`SELECT COUNT(*) FROM graph_edges WHERE target=? AND kind=? AND source<>?`, e.To, e.Kind, e.From).Scan(&count); err != nil {
					return err
				}
				if count != 0 {
					return reject("%s already has an owner for %s", e.To, protocol.DeliveryEdgeStep(e.Kind))
				}
			}
			owner := protocol.DeliveryOwnerFromSource(e.From)
			if owner.Kind != protocol.OwnerNode {
				source, ownerErr := protocol.DeliveryOwnerSource("@"+owner.Kind, protocol.DeliveryEdgeStep(e.Kind))
				if ownerErr != nil || source != e.From {
					return reject("invalid special delivery owner")
				}
			}
			// The tree's endpoints are Agents, which only the typed check knows.
			if s.graphRefsOn.Load() || e.Kind == protocol.EdgeReportsTo {
				if err = liveEdgeEndpoints(tx, e); err != nil {
					return err
				}
			} else {
				if owner.Kind == protocol.OwnerNode && e.From != "*" {
					if _, err = GraphKind(tx, e.From); err != nil {
						return err
					}
				}
				if _, err = GraphKind(tx, e.To); err != nil {
					return err
				}
			}
			_, err = tx.Exec(`INSERT INTO graph_edges(source,target,kind,mode,rule) VALUES(?,?,?,?,?) ON CONFLICT(source,target,kind) DO UPDATE SET mode=excluded.mode,rule=excluded.rule`, e.From, e.To, e.Kind, e.Mode, e.Rule)
		}
	case "node":
		var live bool
		if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM agents WHERE id=? AND tombstone=0)`, node).Scan(&live); err != nil {
			return err
		}
		kind := ""
		if live {
			kind = "agent"
		}
		if kind != value {
			return reject("node changed since that history entry")
		}
		if old == "" {
			var n int
			if err = tx.QueryRow(`SELECT (SELECT COUNT(*) FROM graph_edges WHERE (source=? OR target=?) AND kind<>'reports_to') + (SELECT COUNT(*) FROM charter_values WHERE level='repo' AND scope=?) + (SELECT COUNT(*) FROM setting_values WHERE level='repo' AND scope=?)`, node, node, node, node).Scan(&n); err != nil {
				return err
			}
			if n != 0 {
				return reject("node has edges or charter")
			}
			if _, err = tx.Exec(`UPDATE repos SET lead_agent_id=NULL WHERE lead_agent_id=?`, node); err != nil {
				return err
			}
			_, err = tx.Exec(`UPDATE agents SET tombstone=1, updated_at=? WHERE id=?`, now, node)
		} else {
			if _, e := GraphKind(tx, node); e == nil {
				return reject("node already exists")
			} else if _, ok := e.(Rejection); !ok {
				return e
			}
			if old != "agent" {
				return reject("unknown node kind %q", old)
			}
			var exists bool
			if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM agents WHERE id=?)`, node).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return reject("unknown node %q", node)
			}
			_, err = tx.Exec(`UPDATE agents SET tombstone=0, updated_at=? WHERE id=?`, now, node)
		}
	default:
		return reject("unknown history type %s", typ)
	}
	if err != nil {
		return err
	}
	if err = GraphRecord(tx, typ, node, attr, value, old, actor, now); err != nil {
		return err
	}
	maturityChanged := typ == "charter" && attr == "maturity" && old != value
	ownerChanged := typ == "edge" && protocol.DeliveryEdgeStep(attr) != ""
	if maturityChanged || ownerChanged {
		if err = BumpSettingsRevision(tx); err != nil {
			return err
		}
	}
	if len(validate) > 0 && validate[0] {
		return nil
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if maturityChanged || ownerChanged {
		s.refreshDeliveryTasks()
		s.settingsNotify()
	}
	return nil
}

// SetEdge validates and stores a directed graph edge.
func (s *Store) SetEdge(e protocol.Edge, actor string, validate ...bool) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = SetEdgeTx(tx, e, actor, s.now().UnixNano()); err != nil {
		return err
	}
	if len(validate) > 0 && validate[0] {
		return nil
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if protocol.DeliveryEdgeStep(e.Kind) != "" {
		s.refreshDeliveryTasks()
		s.settingsNotify()
	}
	return nil
}

// SetDeliveryOwner replaces a step's assignment in one transaction. The
// expected owner prevents an old Settings screen from overwriting a change.
func (s *Store) SetDeliveryOwner(q protocol.DeliveryOwnerSetRequest, actor string) error {
	if !ActorAllowed(actor, "rule") {
		return reject("only the owner may change delivery step owners")
	}
	kind := protocol.DeliveryRefEdge(q.Step, q.For, q.AfterMerge)
	if kind == "" || q.Project == "" {
		return reject("invalid project or delivery step")
	}
	node, err := protocol.DeliveryOwnerSource(q.Node, q.Step)
	if err != nil {
		return reject("%v", err)
	}
	expect, err := protocol.DeliveryOwnerSource(q.Expect, q.Step)
	if err != nil {
		return reject("%v", err)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	projectKind, err := GraphKind(tx, q.Project)
	if err != nil {
		return err
	}
	if projectKind != "component" {
		return reject("delivery owners are assigned to a project")
	}
	rows, err := tx.Query(`SELECT source,mode,rule FROM graph_edges WHERE target=? AND kind=? ORDER BY source`, q.Project, kind)
	if err != nil {
		return err
	}
	var existing []protocol.Edge
	for rows.Next() {
		e := protocol.Edge{To: q.Project, Kind: kind}
		if err := rows.Scan(&e.From, &e.Mode, &e.Rule); err != nil {
			rows.Close()
			return err
		}
		existing = append(existing, e)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if len(existing) > 1 {
		return reject("%s has more than one %s edge; resolve the edges first", q.Project, kind)
	}
	current := ""
	if len(existing) == 1 {
		current = existing[0].From
	}
	if current != expect {
		return reject("%s owner changed; reload Settings", q.Step)
	}
	if current == node {
		return nil
	}
	if current != "" {
		if _, err := tx.Exec(`DELETE FROM graph_edges WHERE source=? AND target=? AND kind=?`, current, q.Project, kind); err != nil {
			return err
		}
		old, _ := json.Marshal(existing[0])
		if err := GraphRecord(tx, "edge", current, kind, string(old), "", actor, s.now().UnixNano()); err != nil {
			return err
		}
	}
	if node != "" {
		if err := SetEdgeTx(tx, protocol.Edge{From: node, To: q.Project, Kind: kind}, actor, s.now().UnixNano()); err != nil {
			return err
		}
	} else if err := BumpSettingsRevision(tx); err != nil {
		return err
	}
	_, err = tx.Exec(`UPDATE messages SET state='expired' WHERE state IN ('stored','dispatched') AND id IN
        (SELECT d.value FROM delivery_step_tasks t JOIN delivery_changes c ON c.id=t.change_id JOIN json_each(t.notices) d
        WHERE c.project=? AND t.step=? AND t.for_step=? AND t.after_merge=? AND t.claimed_by='')`, q.Project, q.Step, q.For, BoolInt(q.AfterMerge))
	if err != nil {
		return err
	}
	owner := protocol.DeliveryOwnerFromSource(node)
	if owner.Kind == protocol.OwnerNode && node != "" {
		_, err = tx.Exec(`UPDATE delivery_step_tasks SET owner_node=?, urgent=1 WHERE claimed_by='' AND step=? AND for_step=? AND after_merge=? AND change_id IN (SELECT id FROM delivery_changes WHERE project=?)`, node, q.Step, q.For, BoolInt(q.AfterMerge), q.Project)
	} else {
		err = s.endStepTasks(tx, `t.claimed_by='' AND t.step=? AND t.for_step=? AND t.after_merge=? AND t.change_id IN (SELECT id FROM delivery_changes WHERE project=?)`, q.Step, q.For, BoolInt(q.AfterMerge), q.Project)
	}
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.refreshDeliveryTasks()
	s.settingsNotify()
	return nil
}

func SetEdgeTx(tx *sql.Tx, e protocol.Edge, actor string, now int64) error {
	if e.Kind == protocol.EdgeCalls {
		return errCallsEdge
	}
	if err := ValidateEdgeRefs(e); err != nil {
		return err
	}
	typed := e.FromRef != nil
	enabled, err := GraphRefGateOn(tx)
	if err != nil {
		return err
	}
	if enabled {
		if err := liveEdgeEndpoints(tx, e); err != nil {
			return err
		}
	}
	if typed {
		if !enabled {
			return reject("typed Graph cutover is waiting for all machines to upgrade")
		}
		for _, ref := range []*protocol.GraphRef{e.FromRef, e.ToRef} {
			if ref.Kind == "special" {
				continue
			}
			table := "repos"
			if ref.Kind == "agent" {
				table = "agents"
			}
			var exists bool
			live := " AND archived=0"
			if ref.Kind == "agent" {
				live = " AND tombstone=0"
			}
			if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM `+table+` WHERE id=?`+live+`)`, ref.ID).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return reject("unknown %s endpoint", ref.Kind)
			}
		}
	}
	same := e.From == e.To && (!typed || *e.FromRef == *e.ToRef)
	// History retains the old keys; its typed columns supply endpoint kinds.
	e = LegacyRefEdge(e)
	if same {
		return reject("self edge")
	}
	if e.Rule == "" {
		e.Rule = "normal"
	}
	if e.Rule != "normal" && e.Rule != "auto" && e.Rule != "ask" && e.Rule != "never" {
		return reject("invalid edge rule")
	}
	if e.Kind == protocol.EdgeReportsTo {
		return reject(ReportsToRefusal)
	}
	deliveryEdge := protocol.DeliveryEdgeStep(e.Kind) != "" && e.Kind != "deploys"
	if e.Kind != "depends" && e.Kind != "deploys" && !deliveryEdge {
		return reject("invalid edge kind")
	}
	if protocol.DeliveryEdgeStep(e.Kind) != "" && !ActorAllowed(actor, "rule") {
		return reject("only the owner may change delivery step owners")
	}
	if e.Mode != "" {
		return reject("an edge has no mode")
	}
	from := "component"
	special := protocol.DeliveryOwnerFromSource(e.From)
	if special.Kind != protocol.OwnerNode {
		if !deliveryEdge {
			return reject("special owner requires a delivery assignment")
		}
		resolved, err := protocol.DeliveryOwnerSource("@"+special.Kind, protocol.DeliveryEdgeStep(e.Kind))
		if err != nil {
			return reject("%v", err)
		}
		if resolved != e.From {
			return reject("unknown special delivery owner")
		}
	} else if e.From != "*" {
		if typed {
			from = "component"
		} else {
			from, err = GraphKind(tx, e.From)
		}
		if err != nil {
			return err
		}
	} else if e.Kind != "depends" {
		return reject("wildcard requires dependency")
	}
	to := "component"
	if !typed {
		to, err = GraphKind(tx, e.To)
	}
	if err != nil {
		return err
	}
	if deliveryEdge {
		if to != "component" || (from != "component" && from != "agent") {
			return reject("delivery owner requires a component or agent to a component")
		}
		var count int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM graph_edges WHERE target=? AND kind=? AND source<>?`, e.To, e.Kind, e.From).Scan(&count); err != nil {
			return err
		}
		if count != 0 {
			return reject("%s already has an owner for %s", e.To, protocol.DeliveryEdgeStep(e.Kind))
		}
	}
	return storeEdgeTx(tx, e, actor, now)
}

// storeEdgeTx writes a checked edge and its history entry.
func storeEdgeTx(tx *sql.Tx, e protocol.Edge, actor string, now int64) error {
	var old protocol.Edge
	old.From = e.From
	old.To = e.To
	old.Kind = e.Kind
	err := tx.QueryRow(`SELECT mode,rule FROM graph_edges WHERE source=? AND target=? AND kind=?`, e.From, e.To, e.Kind).Scan(&old.Mode, &old.Rule)
	previous := ""
	if err == nil {
		b, _ := json.Marshal(old)
		previous = string(b)
	} else if err != sql.ErrNoRows {
		return err
	}
	b, _ := json.Marshal(e)
	if previous == string(b) {
		return nil
	}
	if _, err = tx.Exec(`INSERT INTO graph_edges(source,target,kind,mode,rule) VALUES(?,?,?,?,?) ON CONFLICT(source,target,kind) DO UPDATE SET mode=excluded.mode,rule=excluded.rule`, e.From, e.To, e.Kind, e.Mode, e.Rule); err != nil {
		return err
	}
	if err = GraphRecord(tx, "edge", e.From, e.Kind, previous, string(b), actor, now); err != nil {
		return err
	}
	if protocol.DeliveryEdgeStep(e.Kind) != "" {
		if err := BumpSettingsRevision(tx); err != nil {
			return err
		}
	}
	return nil
}

// RemoveEdge deletes an edge and records its previous value.
func (s *Store) RemoveEdge(e protocol.Edge, actor string, validate ...bool) error {
	if e.Kind == protocol.EdgeCalls {
		return errCallsEdge
	}
	if err := ValidateEdgeRefs(e); err != nil {
		return err
	}
	if e.FromRef != nil {
		if err := s.RequireGraphRefs(); err != nil {
			return err
		}
	}
	e = LegacyRefEdge(e)
	if protocol.DeliveryEdgeStep(e.Kind) != "" && !ActorAllowed(actor, "rule") {
		return reject("only the owner may change delivery step owners")
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	err = tx.QueryRow(`SELECT mode,rule FROM graph_edges WHERE source=? AND target=? AND kind=?`, e.From, e.To, e.Kind).Scan(&e.Mode, &e.Rule)
	if err != nil {
		return err
	}
	b, _ := json.Marshal(e)
	if _, err = tx.Exec(`DELETE FROM graph_edges WHERE source=? AND target=? AND kind=?`, e.From, e.To, e.Kind); err != nil {
		return err
	}
	if err = GraphRecord(tx, "edge", e.From, e.Kind, string(b), "", actor, s.now().UnixNano()); err != nil {
		return err
	}
	if protocol.DeliveryEdgeStep(e.Kind) != "" {
		if err := BumpSettingsRevision(tx); err != nil {
			return err
		}
	}
	if len(validate) > 0 && validate[0] {
		return nil
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if protocol.DeliveryEdgeStep(e.Kind) != "" {
		s.refreshDeliveryTasks()
		s.settingsNotify()
	}
	return nil
}

// GraphNodesTables are the tables and columns GraphNodes reads. The graph reads
// four columns of sessions, and no other: an upsert of a session rewrites its
// status and last_seen, which the graph does not show, so only a change of these
// four moves the graph. Keep it equal to the query there (see readThrough).
var GraphNodesTables = []string{"agents.id", "agents.role", "agents.tombstone", "agents.created_at", "repos.created_at", "charter_values",
	"projects", "sessions.repo_project", "sessions.repo_root", "sessions.archived_at", "sessions.graph_excluded", "graph_edges"}

// GraphTables are the tables GraphWith reads, through every function it calls:
// the nodes, the charters and their levels (CharterTables), the settings
// snapshot, the loops (loopTables) and the edges.
// Keep it equal to those queries (see readThrough).
var GraphTables = TableUnion(GraphNodesTables, CharterTables, settingsTables, loopTables,
	[]string{"graph_edges"})

// Graph returns explicit and implicit nodes and all edges.
//
// The read is kept until one of GraphTables is written, and each caller gets
// a copy. What else decides the result is in the key: the temporary folders
// (a project under one is no project), the home folder and the Graph cutover.
func (s *Store) Graph() (protocol.Graph, error) {
	home, _ := os.UserHomeDir()
	key := "graph|" + strings.Join(s.tempRoots(), "\x00") + "|" + home + "|" + os.TempDir() + "|" + os.Getenv("TMPDIR")
	if s.graphRefsOn.Load() {
		key += "|refs"
	}
	v, err := s.readThrough(key, GraphTables, false, func() (any, error) {
		g, err := s.GraphWith(nil)
		return g, err
	})
	if err != nil {
		return protocol.Graph{Nodes: []protocol.Node{}, Edges: []protocol.Edge{}}, err
	}
	return CopyOf(v.(protocol.Graph)), nil
}

// explicitNodesSQL lists the repos that have a charter value. A repo kept
// visible by an edge is not here, because the edge branches of the node read
// already list it. The columns are name, kind, created_at (the time of the repo,
// 0 when it has no repos row) and a rank.
const explicitNodesSQL = `SELECT c.scope AS name,'component' AS kind,COALESCE(r.created_at,0) AS created_at,1 AS rank FROM (SELECT DISTINCT scope FROM charter_values WHERE level='repo') c LEFT JOIN repos r ON r.id=c.scope`

// chartedSQL lists the repos that have a charter value. The other branches of
// the node read leave them out with NOT IN, which is cheaper than one lookup of
// charter_values for each session row.
const chartedSQL = `SELECT scope FROM charter_values WHERE level='repo'`

// GraphNodes lists the explicit and implicit nodes, ordered by name, without
// their charters and edges.
func (s *Store) GraphNodes() ([]protocol.Node, error) {
	// A name can come from several branches. The loop keeps the first row of a
	// name, and the last column puts the explicit rows first. Sessions are the
	// long branch, so it leaves out the repos with a charter in SQL. The small
	// branches (projects, edges) send their rows and the loop drops the repeats.
	rows, err := s.db.Query(`SELECT name,kind,created_at,1,'',2,rank FROM (` + explicitNodesSQL + `)
 UNION ALL SELECT name,'component',0,0,path,graph_excluded,2 FROM projects WHERE graph_excluded<>1
 UNION ALL SELECT DISTINCT repo_project,'component',0,0,repo_root,graph_excluded,2 FROM sessions WHERE archived_at=0 AND graph_excluded<>1 AND repo_project<>'' AND repo_project NOT IN (` + chartedSQL + `)
 UNION ALL SELECT source,'component',0,1,'',2,2 FROM graph_edges WHERE kind<>'reports_to' AND source<>'*' AND source NOT LIKE '/delivery/%'
 UNION ALL SELECT target,'component',0,1,'',2,2 FROM graph_edges WHERE kind<>'reports_to' ORDER BY 1,7`)
	if err != nil {
		return nil, err
	}
	out := []protocol.Node{}
	seen := map[string]bool{}
	for rows.Next() {
		var n protocol.Node
		var root string
		var explicit, checked, rank int
		if err = rows.Scan(&n.Name, &n.Kind, &n.CreatedAt, &explicit, &root, &checked, &rank); err != nil {
			rows.Close()
			return nil, err
		}
		if explicit == 0 && (root == "" || (checked == 0 && !s.graphProjectRoot(root))) {
			continue
		}
		if seen[n.Name] {
			continue
		}
		seen[n.Name] = true
		out = append(out, n)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GraphWith is Graph with the settings snapshot the caller has already read.
// A nil snapshot is read here.
func (s *Store) GraphWith(snapshot *settings.Snapshot) (protocol.Graph, error) {
	g := protocol.Graph{Nodes: []protocol.Node{}, Edges: []protocol.Edge{}}
	nodes, err := s.GraphNodes()
	if err != nil {
		return g, err
	}
	g.Nodes = nodes
	charterQuery := `SELECT scope,attr,value FROM charter_values WHERE level='repo'`
	rows, err := s.db.Query(charterQuery)
	if err != nil {
		return g, err
	}
	byName := map[string]*protocol.Node{}
	byLower := map[string]*protocol.Node{}
	for i := range g.Nodes {
		byName[g.Nodes[i].Name] = &g.Nodes[i]
		byLower[strings.ToLower(g.Nodes[i].Name)] = &g.Nodes[i]
	}
	for rows.Next() {
		var name, attr, value string
		if err = rows.Scan(&name, &attr, &value); err != nil {
			rows.Close()
			return g, err
		}
		n := byName[name]
		if n == nil {
			rows.Close()
			return g, fmt.Errorf("orphan charter: %s", name)
		}
		switch attr {
		case "purpose":
			n.Charter.Purpose = value
		case "maturity":
			n.Charter.Maturity = value
		case "accepts":
			n.Charter.Accepts = value
		case "refuses":
			n.Charter.Refuses = value
		case "feature_requests":
			n.Charter.FeatureRequests = value
		case "escalate":
			n.Charter.Escalate = value
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return g, err
	}
	if err = s.applyEffectiveCharters(&g); err != nil {
		return g, err
	}
	var snap settings.Snapshot
	if snapshot != nil {
		snap = *snapshot
	} else if snap, err = s.settingsSnapshot(); err != nil {
		return g, err
	}
	for _, v := range snap.Values {
		if (v.Level != "repo" && v.Level != "agent") || v.Item != "" {
			continue
		}
		n := byName[v.Scope]
		if n == nil {
			continue
		}
		for old, key := range deliveryNodeKeys {
			if key != v.Key {
				continue
			}
			var value string
			if json.Unmarshal(v.Value, &value) != nil || protocol.ValidateNodeSetting(old, value) != nil {
				continue
			}
			if n.Settings == nil {
				n.Settings = map[string]string{}
			}
			n.Settings[old] = value
		}
	}
	for i := range g.Nodes {
		n := &g.Nodes[i]
		n.Settings = NodeEffectiveSettings(snap, n.Name, n.Charter.Maturity, n.Settings)
		if len(n.Settings) == 0 {
			n.Settings = nil
		}
	}
	if err = s.applyLoopsToGraph(&g); err != nil {
		return g, err
	}
	// The org tree (reports_to) is read on its own; the Graph shows it once
	// its readers move (decision 0160).
	rows, err = s.db.Query(`SELECT source,target,kind,mode,rule FROM graph_edges WHERE kind<>'reports_to' ORDER BY source,target,kind`)
	if err != nil {
		return g, err
	}
	defer rows.Close()
	for rows.Next() {
		var e protocol.Edge
		if err = rows.Scan(&e.From, &e.To, &e.Kind, &e.Mode, &e.Rule); err != nil {
			return g, err
		}
		g.Edges = append(g.Edges, e)
	}
	return g, rows.Err()
}

// CTOGraphHistory returns all attributed CTO changes after a history ID.
func (s *Store) CTOGraphHistory(after int64) ([]protocol.CTOGraphChange, error) {
	typed, err := s.GraphRefsEnabled()
	if err != nil {
		return nil, err
	}
	targetColumn := "''"
	if typed {
		targetColumn = "target_kind"
	}
	rows, err := s.db.Query(`SELECT id,type,node,attr,old_value,new_value,at,`+targetColumn+` FROM graph_history WHERE (actor='cto' OR actor IN ('CTO (minor)','CTO (owner window)',?)) AND id>? ORDER BY id`, protocol.CTOOwnerWordsActor, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []protocol.CTOGraphChange{}
	for rows.Next() {
		var v protocol.CTOGraphChange
		var targetKind string
		if err = rows.Scan(&v.ID, &v.Kind, &v.Node, &v.Attr, &v.OldValue, &v.NewValue, &v.At, &targetKind); err != nil {
			return nil, err
		}
		if typed {
			if v.Kind == "edge" {
				for _, raw := range []*string{&v.OldValue, &v.NewValue} {
					if *raw == "" {
						continue
					}
					var edge protocol.Edge
					if err = json.Unmarshal([]byte(*raw), &edge); err != nil {
						return nil, err
					}
					TypedHistoryEdge(&edge)
					v.Ref = edge.FromRef
					b, _ := json.Marshal(edge)
					*raw = string(b)
				}
			} else {
				if v.Kind == "node" {
					targetKind = "agent"
				}
				if targetKind != "" {
					id := v.Node
					if targetKind == "agent" && id == protocol.CTONodeName {
						id = "cto"
					}
					v.Ref = &protocol.GraphRef{Kind: targetKind, ID: id}
				}
			}
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Store) CTOLastGraphID() (int64, error) {
	var id int64
	err := s.db.QueryRow(`SELECT COALESCE(MAX(id),0) FROM graph_history WHERE actor='cto' OR actor IN ('CTO (minor)','CTO (owner window)',?)`, protocol.CTOOwnerWordsActor).Scan(&id)
	return id, err
}
