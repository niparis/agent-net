package gateway

import (
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// Clearing a Repo lead must not make the graph name the owner as lead.
func TestClearedRepoLeadIsNotTheRepoOwner(t *testing.T) {
	t.Parallel()
	s := typedStore(t)
	var node, outsider string
	if err := s.db.QueryRow(`SELECT node_id FROM sessions WHERE repo_id='demo'`).Scan(&node); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT id FROM sessions WHERE repo_id='other'`).Scan(&outsider); err != nil {
		t.Fatal(err)
	}
	helper, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "pi", NativeID: "helper", Repo: protocol.RepoInfo{Project: "demo"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`UPDATE sessions SET agent_id='helper' WHERE id=?`, helper); err != nil {
		t.Fatal(err)
	}
	if err = s.SetLead(protocol.LeadSetRequest{Ref: protocol.GraphRef{Kind: "repo", ID: "demo"}}, "owner", false); err != nil {
		t.Fatal(err)
	}
	m, _, route, err := s.StoreLeadMessage(protocol.MsgSend{Sender: outsider, Recipient: helper, Body: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	if m.To != helper || route != "" {
		t.Fatalf("request went to %s (%q), want the helper with no lead", m.To, route)
	}
	g, err := s.GraphForRefWithPlaces(&protocol.GraphRef{Kind: "repo", ID: "demo"}, true)
	if err != nil {
		t.Fatal(err)
	}
	repo := graphNodeByRef(t, g, protocol.GraphRef{Kind: "repo", ID: "demo"})
	if repo.Place == nil {
		t.Fatal("repo node has no place")
	}
	if repo.Place.RepoLead != "" {
		t.Fatalf("the graph names %q as the repo lead, after the lead was cleared", repo.Place.RepoLead)
	}
}

// The place text names the parent the tree stores. A Repo lead is under the
// CTO and is told so.
func TestPlaceTextNamesTheTreeParent(t *testing.T) {
	t.Parallel()
	r := newPlaceRig(t)
	text, err := r.s.placeText(r.lead)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "Your lead: the CTO.") {
		t.Fatalf("place text does not name the tree parent:\n%s", text)
	}
	g, err := r.s.GraphForRefWithPlaces(&protocol.GraphRef{Kind: "agent", ID: "other"}, true)
	if err != nil {
		t.Fatal(err)
	}
	node := graphNodeByRef(t, g, protocol.GraphRef{Kind: "agent", ID: "other"})
	if node.Place == nil || node.Place.ReportsTo != "the CTO" {
		t.Fatalf("graph place reports to %+v, want the tree parent", node.Place)
	}
}

// One Repo lead rule: the repo lead column is the only source, and
// routing, place text and the graph all name the explicit lead Agent.
func TestOneRepoLeadRuleNamesTheRepoLeadsAgent(t *testing.T) {
	t.Parallel()
	s := typedStore(t)
	var node string
	if err := s.db.QueryRow(`SELECT node_id FROM sessions WHERE repo_id='demo'`).Scan(&node); err != nil {
		t.Fatal(err)
	}
	lead, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "lead-other", Repo: protocol.RepoInfo{Project: "demo"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`UPDATE sessions SET agent_id='other',name='other' WHERE id=?`, lead); err != nil {
		t.Fatal(err)
	}
	if err = s.SetLead(protocol.LeadSetRequest{Ref: protocol.GraphRef{Kind: "repo", ID: "demo"},
		Lead: &protocol.GraphRef{Kind: "session", ID: lead}}, "owner", false); err != nil {
		t.Fatal(err)
	}
	helper, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "pi", NativeID: "helper", Repo: protocol.RepoInfo{Project: "demo"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`UPDATE sessions SET agent_id='helper' WHERE id=?`, helper); err != nil {
		t.Fatal(err)
	}
	ids, _ := graphSessions(t, s, "outside")
	m, _, route, err := s.StoreLeadMessage(protocol.MsgSend{Sender: ids["outside"], Recipient: helper, Body: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	if m.To != lead || !strings.Contains(route, "lead of demo") {
		t.Fatalf("request went to %s (%q), want the explicit lead session %s", m.To, route, lead)
	}
	text, err := s.placeText(lead)
	if err != nil || !strings.Contains(text, "You lead repo demo") {
		t.Fatalf("place text: %q %v", text, err)
	}
	g, err := s.GraphForRefWithPlaces(&protocol.GraphRef{Kind: "repo", ID: "demo"}, true)
	if err != nil {
		t.Fatal(err)
	}
	repo := graphNodeByRef(t, g, protocol.GraphRef{Kind: "repo", ID: "demo"})
	if repo.Place == nil || repo.Place.RepoLead != "other" {
		t.Fatalf("graph repo lead: %+v", repo.Place)
	}
	var stored string
	if err := s.db.QueryRow(`SELECT lead_agent_id FROM repos WHERE id='demo'`).Scan(&stored); err != nil || stored != "other" {
		t.Fatalf("stored repo lead=%q %v", stored, err)
	}
}
