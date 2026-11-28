package gateway

import (
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// chiefAgent is the Agent the chief session runs as in these tests.
const chiefAgent = "chief-of-staff"

// namedChiefRig is the place rig with its member session running as a chief
// Agent that has no charter yet.
func namedChiefRig(t *testing.T) placeRig {
	t.Helper()
	r := newPlaceRig(t)
	if _, err := r.s.db.Exec(`INSERT INTO agents(id,display_name,role,created_at,updated_at,tombstone) VALUES(?,?,'',1,1,0)`, chiefAgent, chiefAgent); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.Exec(`UPDATE sessions SET agent_id=? WHERE id=?`, chiefAgent, r.member); err != nil {
		t.Fatal(err)
	}
	return r
}

// agentCharterValues reads the agent-level charter of agent.
func agentCharterValues(t *testing.T, s *Store, agent string) map[string]string {
	t.Helper()
	rows, err := s.db.Query(`SELECT attr,value FROM charter_values WHERE level='agent' AND scope=?`, agent)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var attr, value string
		if err := rows.Scan(&attr, &value); err != nil {
			t.Fatal(err)
		}
		got[attr] = value
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return got
}

// Naming a chief gives its Agent the default charter, so a new or reset chief
// needs no hand edits.
func TestChiefDefaultCharterFillsANewChief(t *testing.T) {
	r := namedChiefRig(t)
	if err := r.s.SetChief(protocol.ChiefSetRequest{SessionID: r.member}, "owner"); err != nil {
		t.Fatal(err)
	}
	got := agentCharterValues(t, r.s, chiefAgent)
	for _, attr := range []string{"accepts", "refuses", "escalate"} {
		if got[attr] == "" {
			t.Errorf("%s is empty after the chief was named: %v", attr, got)
		}
	}
	if got["work_mode"] != protocol.WorkModeOnRequest {
		t.Errorf("work_mode = %q, want %q: the chief must not run as workers_code", got["work_mode"], protocol.WorkModeOnRequest)
	}
}

// The default fills only empty fields. A value the owner set stays.
func TestChiefDefaultCharterKeepsTheOwnersWords(t *testing.T) {
	r := namedChiefRig(t)
	setLevel(t, r.s, protocol.CharterSetRequest{Level: "agent", Node: chiefAgent, Attr: "refuses", Value: "Owner's own refuses"})
	if err := r.s.SetChief(protocol.ChiefSetRequest{SessionID: r.member}, "owner"); err != nil {
		t.Fatal(err)
	}
	got := agentCharterValues(t, r.s, chiefAgent)
	if got["refuses"] != "Owner's own refuses" {
		t.Errorf("refuses = %q, want the owner's words kept", got["refuses"])
	}
	if got["accepts"] == "" || got["escalate"] == "" {
		t.Errorf("the empty fields were not filled: %v", got)
	}
}
