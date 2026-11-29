package gateway

import (
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestComputedOrgTreeAndStaleLeadBug(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	lead2Session := agentSession(t, s, "demo", "lead2")
	visitorSession := agentSession(t, s, "demo", "visitor")

	// Set up team + chief + merger to cover the live org shape.
	if err := s.GraphLifecycle("agent.create", protocol.GraphLifecycleRequest{Name: "chief-agent"}, "owner", false); err != nil {
		t.Fatal(err)
	}
	node, _, err := s.CreateNode("h2", "linux")
	if err != nil {
		t.Fatal(err)
	}
	chiefSess, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "chief-nat"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE sessions SET agent_id='chief-agent' WHERE id=?`, chiefSess); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT OR REPLACE INTO gateway_state(key,value,updated_at) VALUES('chief_session',?,1)`, chiefSess); err != nil {
		t.Fatal(err)
	}
	teamWrite(t, s, protocol.TeamWrite{Action: "create", ID: "t_eng", Name: "Eng", Owner: &protocol.GraphRef{Kind: "agent", ID: "other"}})
	teamWrite(t, s, protocol.TeamWrite{Action: "membership", ID: "t_eng", Member: &protocol.GraphRef{Kind: "repo", ID: "demo"}})

	parents, err := agentParentsQ(s.db)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"cto":         protocol.OrgRoot,
		"chief-agent": protocol.OrgRoot,
		"other":       "cto",
		"demo":        "other",
		"visitor":     "demo",
		"lead2":       "demo",
	}
	for k, v := range want {
		if parents[k] != v {
			t.Fatalf("parents[%q] = %q, want %q", k, parents[k], v)
		}
	}

	// Changing the repo lead immediately moves visitor's reports_to without
	// any stored reports_to edge (fixes the stale-edge bug).
	leadSession(t, s, protocol.GraphRef{Kind: "repo", ID: "demo"}, lead2Session)
	parents, err = agentParentsQ(s.db)
	if err != nil {
		t.Fatal(err)
	}
	if parents["visitor"] != "lead2" {
		t.Fatalf("after lead change, visitor reports_to=%q, want lead2", parents["visitor"])
	}
	g, err := s.GraphForRoot(nil, "")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, n := range g.Nodes {
		if n.Ref != nil && n.Ref.Kind == "agent" && n.Ref.ID == "visitor" {
			found = true
			if n.ReportsTo != "lead2" {
				t.Fatalf("GraphForRoot visitor ReportsTo=%q, want lead2", n.ReportsTo)
			}
		}
	}
	if !found {
		t.Fatal("visitor not found in GraphForRoot")
	}
	// The Sessions tree places a session through its Agent's lead session
	// (decision 0193), so the visitor session leads its Agent here.
	if _, err := s.db.Exec(`UPDATE agents SET lead_session=? WHERE id='visitor'`, visitorSession); err != nil {
		t.Fatal(err)
	}
	visitorView, _, err := s.Agent(visitorSession)
	if err != nil {
		t.Fatal(err)
	}
	if reportsTo, _, err := s.sessionOrgLines(visitorView); err != nil || !strings.HasPrefix(reportsTo, "lead2") {
		t.Fatalf("sessionOrgLines=%q err=%v, want prefix lead2", reportsTo, err)
	}
	// An explicit move is not refused: it is stored and wins over the lead.
	if err := s.SetEdge(protocol.Edge{From: "visitor", To: "other", Kind: protocol.EdgeReportsTo}, "owner"); err != nil {
		t.Fatalf("explicit reports_to move: %v", err)
	}
	if parents, err = agentParentsQ(s.db); err != nil || parents["visitor"] != "other" {
		t.Fatalf("after an explicit move visitor reports to %q (%v), want other", parents["visitor"], err)
	}
}
