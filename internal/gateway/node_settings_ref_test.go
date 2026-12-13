package gateway

import (
	"database/sql"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// Work mode is a charter attribute. A ref to an agent must write the agent's
// charter, and the repo of the same name keeps its own.
func TestNodeSettingRefWorkModeWritesTheLevelItNames(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	_, node := graphSessions(t, s, "dup")
	if err := s.SetNodeGraphRefs(node, "v0.4.145", true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT OR REPLACE INTO gateway_state(key,value,updated_at) VALUES('graph_ref_gate','1',0)`); err != nil {
		t.Fatal(err)
	}
	if err := s.loadGraphRefs(); err != nil {
		t.Fatal(err)
	}
	agent := protocol.GraphRef{Kind: "agent", ID: "dup"}
	if err := s.SetNodeSettingRef(agent, protocol.SettingWorkMode, "workers_code", "owner"); err != nil {
		t.Fatal(err)
	}
	if got := scopedWorkMode(t, s, "agent", "dup"); got != "workers_code" {
		t.Fatalf("agent work_mode = %q, want workers_code", got)
	}
	if got := scopedWorkMode(t, s, "repo", "dup"); got != "" {
		t.Fatalf("repo work_mode = %q, want unchanged", got)
	}
}

func scopedWorkMode(t *testing.T, s *Store, level, scope string) string {
	t.Helper()
	var value string
	err := s.db.QueryRow(`SELECT value FROM charter_values WHERE level=? AND scope=? AND attr='work_mode'`, level, scope).Scan(&value)
	if err != nil && err != sql.ErrNoRows {
		t.Fatal(err)
	}
	return value
}
