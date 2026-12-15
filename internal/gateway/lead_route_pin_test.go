package gateway

import (
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

type leadRig struct {
	s                          *Store
	clk                        *clock
	node, lead, agent          string
	member1, member2, outsider string
}

func newLeadRig(t *testing.T) *leadRig {
	t.Helper()
	s, clk := newTestStore(t)
	s.db.Exec(`INSERT OR REPLACE INTO gateway_state(key,value,updated_at) VALUES('graph_ref_gate','1',0)`)
	if err := s.loadGraphRefs(); err != nil {
		t.Fatal(err)
	}
	ids, node := graphSessions(t, s, "demo", "other")
	lead := ids["demo"]
	var agent string
	if err := s.db.QueryRow(`SELECT agent_id FROM sessions WHERE id=?`, lead).Scan(&agent); err != nil {
		t.Fatal(err)
	}
	r := &leadRig{s: s, clk: clk, node: node, lead: lead, agent: agent, outsider: ids["other"]}
	for i, name := range []string{"homelab-agent 2", "homelab-agent 3"} {
		id, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "member-" + name,
			Cwd: "/w/demo/" + name, Name: name, Repo: protocol.RepoInfo{Root: "/w/demo", Project: "demo"}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`UPDATE sessions SET agent_id=?,last_seen=? WHERE id=?`, agent, clk.now().Add(time.Duration(2-i)*time.Second).UnixNano(), id); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			r.member1 = id
		} else {
			r.member2 = id
		}
	}
	if _, err := s.db.Exec(`UPDATE agents SET lead_session=? WHERE id=?`, lead, agent); err != nil {
		t.Fatal(err)
	}
	return r
}
