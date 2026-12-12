package gateway

import (
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// legacyStateTables is the schema of the tables gatewayStateMigration drops,
// as the shipped migrations made them.
const legacyStateTables = `
CREATE TABLE IF NOT EXISTS graph_node_settings (node TEXT NOT NULL, setting TEXT NOT NULL, value TEXT NOT NULL, updated_at INTEGER NOT NULL, updated_by TEXT NOT NULL, PRIMARY KEY(node, setting));
CREATE TABLE IF NOT EXISTS graph_ref_gate (id INTEGER PRIMARY KEY CHECK(id=1), enabled INTEGER NOT NULL DEFAULT 0, backup TEXT NOT NULL DEFAULT '');
INSERT OR IGNORE INTO graph_ref_gate(id) VALUES(1);
CREATE TABLE IF NOT EXISTS graph_cutover_state (id INTEGER PRIMARY KEY CHECK(id=1), gateway_version TEXT NOT NULL DEFAULT '', upgraded_at INTEGER NOT NULL DEFAULT 0);
INSERT OR IGNORE INTO graph_cutover_state(id) VALUES(1);
CREATE TABLE IF NOT EXISTS skill_archive_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '');
`

// legacyNodeSetting writes a row into graph_node_settings, which a migrated
// store no longer has. A test that replays a step older than the gateway state
// migration needs the row there, as the old version left it.
func legacyNodeSetting(t testing.TB, s *Store, node, setting, value string) {
	t.Helper()
	if _, err := s.db.Exec(legacyStateTables); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO graph_node_settings VALUES(?,?,?,1,'owner')`, node, setting, value); err != nil {
		t.Fatal(err)
	}
}

func stateRows(t testing.TB, s *Store) map[string]string {
	t.Helper()
	rows, err := s.db.Query(`SELECT key,value FROM gateway_state`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			t.Fatal(err)
		}
		out[k] = v
	}
	return out
}

func TestFreshStoreKeepsItsMarkersInGatewayState(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	state := stateRows(t, s)
	for _, key := range []string{"front_door_flush_v1", "org_tree_built", "node_scopes_seeded", "cto_default_charter_v1", "cto_legacy_route_start", "owed_replies_live_since", "graph_ref_gate", "graph_cutover_version"} {
		if _, ok := state[key]; !ok {
			t.Errorf("gateway_state has no %s: %v", key, state)
		}
	}
	if _, ok := state["graph_ref_backup"]; ok {
		t.Error("gateway_state keeps graph_ref_backup, which nothing reads")
	}
}

// An owner setting is in the topic lists of the screens that show it, so a
// write to it refreshes those screens. A marker is not a setting and no screen shows it.
func TestMarkerWriteDoesNotRefreshTheOwnerScreens(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	topics := []string{protocol.TopicNodes, protocol.TopicWorkers}
	before := s.topicVersions()
	if err := stateSet(s.db, "test_marker_key", "1", s.now().UnixNano()); err != nil {
		t.Fatal(err)
	}
	after := s.topicVersions()
	for _, topic := range topics {
		if after[topic] != before[topic] {
			t.Errorf("a marker write moved the %s topic", topic)
		}
	}
	if err := s.setOwner(workerProvidersKey, map[string]any{}, "owner"); err != nil {
		t.Fatal(err)
	}
	moved := s.topicVersions()
	for _, topic := range topics {
		if moved[topic] == after[topic] {
			t.Errorf("an owner setting write did not move the %s topic", topic)
		}
	}
}
