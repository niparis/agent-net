package gateway

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// reportsTo is the parent the org tree computes for an Agent, or "".
func reportsTo(t *testing.T, s *Store, agent string) string {
	t.Helper()
	parents, err := agentParentsQ(s.db)
	if err != nil {
		t.Fatal(err)
	}
	return parents[agent]
}

// typedNode is a daemon connection that reported typed Graph support.
func typedNode(id string) *nodeConn {
	nc := &nodeConn{id: id}
	nc.graphRefs.Store(true)
	return nc
}

func reportsEdge(from, to string) protocol.Edge {
	return protocol.Edge{From: from, To: to, Kind: protocol.EdgeReportsTo}
}

// lastHistoryID is the newest graph_history row.
func lastHistoryID(t *testing.T, s *Store) (id int64, rows int) {
	t.Helper()
	if err := s.db.QueryRow(`SELECT COALESCE(MAX(id),0), COUNT(*) FROM graph_history`).Scan(&id, &rows); err != nil {
		t.Fatal(err)
	}
	return id, rows
}

// An explicit edge_set moves the parent in one write: one history row, one undo.
// The tree follows the Repo leads (decision 0205): a reports_to edge is
// refused with the way to change a lead, and leaves the tree as it was.
func TestReportsToEdgeRefused(t *testing.T) {
	t.Parallel()
	s := typedStore(t)
	before := reportsTo(t, s, "demo")
	err := s.SetEdge(reportsEdge("demo", "other"), "owner")
	if err == nil || !strings.Contains(err.Error(), "lead_set") {
		t.Fatalf("reports_to edge: %v", err)
	}
	if got := reportsTo(t, s, "demo"); got != before {
		t.Fatalf("demo reports to %q after a refused edge, want %q", got, before)
	}
}

// One Agent with three sessions, one of them its lead session: the homelab
// pattern. lead_set stores the session on the Agent and answers the row.
func TestLeadSetStoresTheAgentLeadSession(t *testing.T) {
	s := typedStore(t)
	_, node := graphSessions(t, s)
	var ids []string
	for _, native := range []string{"h1", "h2", "h3"} {
		id, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: native, Repo: protocol.RepoInfo{Root: "/w/homelab", Project: "homelab"}})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	owner, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "owner", NativeID: protocol.OwnerNativeID})
	if err != nil {
		t.Fatal(err)
	}
	g := &Gateway{store: s}
	raw, _ := json.Marshal(protocol.LeadSetRequest{Owner: owner, Ref: protocol.GraphRef{Kind: "repo", ID: "homelab"},
		Lead: &protocol.GraphRef{Kind: "session", ID: ids[1]}})
	out, err := g.handle(context.Background(), typedNode(node), "lead.set", raw)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(out)
	var got protocol.LeadSetResult
	if err := json.Unmarshal(b, &got); err != nil || !got.OK || got.Agent != "homelab" || got.LeadSession != ids[1] {
		t.Fatalf("lead.set answered %s %v", b, err)
	}
	var stored string
	if err := s.db.QueryRow(`SELECT COALESCE(lead_session,'') FROM agents WHERE id='homelab'`).Scan(&stored); err != nil || stored != ids[1] {
		t.Fatalf("agents.lead_session=%q %v", stored, err)
	}
}

// mergerRig registers a merger the way merger_start does.
func mergerRig(t *testing.T) (*Store, string) {
	t.Helper()
	s := typedStore(t)
	var node, session string
	if err := s.db.QueryRow(`SELECT node_id,id FROM sessions WHERE native_id='n-demo'`).Scan(&node, &session); err != nil {
		t.Fatal(err)
	}
	merger, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "merge", Repo: protocol.RepoInfo{Root: "/w/demo", Project: "demo"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetMerger(protocol.MergerSetRequest{Project: "demo", NodeID: node, SessionID: merger, Configure: true}, "owner"); err != nil {
		t.Fatal(err)
	}
	return s, merger
}

func TestMergerStartGivesTheMergerItsOwnAgent(t *testing.T) {
	t.Parallel()
	s, merger := mergerRig(t)
	var agent, name, role, startedBy string
	if err := s.db.QueryRow(`SELECT s.agent_id,a.display_name,a.role,s.started_by FROM sessions s JOIN agents a ON a.id=s.agent_id WHERE s.id=?`, merger).Scan(&agent, &name, &role, &startedBy); err != nil {
		t.Fatal(err)
	}
	if agent != "demo-merger" || name != "demo merger" || role != "merger" || startedBy != protocol.StartedByAgentNet {
		t.Fatalf("merger session: agent=%q name=%q role=%q started_by=%q", agent, name, role, startedBy)
	}
	if got := reportsTo(t, s, "demo-merger"); got != "demo" {
		t.Fatalf("merger reports to %q, want the repo's top agent demo", got)
	}
}

func TestMergerIsNeverALead(t *testing.T) {
	t.Parallel()
	s, merger := mergerRig(t)
	a, ok, err := s.Agent(merger)
	if err != nil || !ok || a.RepoLead {
		t.Fatalf("merger counts as repo lead: %+v %v", a, err)
	}
	for _, lead := range []protocol.GraphRef{{Kind: "agent", ID: "demo-merger"}, {Kind: "session", ID: merger}} {
		if err := s.SetLead(protocol.LeadSetRequest{Ref: protocol.GraphRef{Kind: "repo", ID: "demo"}, Lead: &lead}, "owner", false); err == nil {
			t.Fatalf("lead_set accepted the merger as %s", lead.Kind)
		}
	}
	if err := s.SetEdge(reportsEdge("other", "demo-merger"), "owner"); err == nil {
		t.Fatal("an Agent may not report to a merger")
	}
}

// A restart that replaces a session moves its places in the tree: the caller
// of its workers and its merger place. A merger Agent leads nothing, so a
// stray pin on it is cleared (decision 0193 I1).
func TestReplaceSessionMovesTheTreePlaces(t *testing.T) {
	t.Parallel()
	s, merger := mergerRig(t)
	var node string
	if err := s.db.QueryRow(`SELECT node_id FROM sessions WHERE id=?`, merger).Scan(&node); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE agents SET lead_session=? WHERE id='demo-merger'`, merger); err != nil {
		t.Fatal(err)
	}
	worker, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "w", Worker: &protocol.WorkerInfo{ID: "w_1", Owner: merger}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetSessionOffline(node, merger); err != nil {
		t.Fatal(err)
	}
	fresh, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "merge-2", Repo: protocol.RepoInfo{Root: "/w/demo", Project: "demo"}})
	if err != nil {
		t.Fatal(err)
	}
	if moved, err := s.ReplaceSession(node, merger, fresh); err != nil || !moved {
		t.Fatalf("replace: %v %v", moved, err)
	}
	var lead, owner, place string
	if err := s.db.QueryRow(`SELECT (SELECT COALESCE(lead_session,'') FROM agents WHERE id='demo-merger'),
		(SELECT json_extract(worker,'$.owner') FROM sessions WHERE id=?),
		(SELECT session_id FROM `+mergerRowsSQL+` WHERE project='demo')`, worker).Scan(&lead, &owner, &place); err != nil {
		t.Fatal(err)
	}
	if lead != "" || owner != fresh || place != fresh {
		t.Fatalf("lead_session=%q worker owner=%q merger=%q, want no lead session and %q", lead, owner, place, fresh)
	}
}

func TestSessionsRecordWhoStartedThem(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	node, _, err := s.CreateNode("h1", "linux")
	if err != nil {
		t.Fatal(err)
	}
	owner, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "owner", NativeID: protocol.OwnerNativeID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.AddProjects(node, protocol.ProjectAdd{Projects: []protocol.ProjectEntry{{Name: "repo", Path: "/code/repo"}}}); err != nil {
		t.Fatal(err)
	}
	if err = s.ReserveSessionAgent(node, protocol.SessionAgentReservation{Owner: owner, AgentID: "repo", Harness: "pi", NativeID: "chosen"}); err != nil {
		t.Fatal(err)
	}
	repo := protocol.RepoInfo{Root: "/code/repo", Project: "repo"}
	found, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "found", Repo: repo})
	if err != nil {
		t.Fatal(err)
	}
	chosen, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "pi", NativeID: "chosen", Repo: repo})
	if err != nil {
		t.Fatal(err)
	}
	worker, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "w", Worker: &protocol.WorkerInfo{ID: "w_1", Owner: found}})
	if err != nil {
		t.Fatal(err)
	}
	cto, err := s.RegisterCTOSession(node)
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{found: protocol.StartedByOwner, chosen: protocol.StartedByAgentNet,
		worker: protocol.StartedByAgentNet, cto: protocol.StartedByAgentNet} {
		var got string
		if err := s.db.QueryRow(`SELECT started_by FROM sessions WHERE id=?`, id).Scan(&got); err != nil || got != want {
			t.Fatalf("session %s started_by=%q, want %q (%v)", id, got, want, err)
		}
	}
}

// A merger runs as its own Agent now. A message sent to it from outside its
// Repo still reaches it, as when it ran as the Repo's Agent; it is not
// redirected to the Repo lead.
func TestLeadRouteKeepsAMessageToTheMerger(t *testing.T) {
	t.Parallel()
	s, merger := mergerRig(t)
	var outsider string
	if err := s.db.QueryRow(`SELECT id FROM sessions WHERE native_id='n-other'`).Scan(&outsider); err != nil {
		t.Fatal(err)
	}
	m, _, route, err := s.StoreLeadMessage(protocol.MsgSend{Sender: outsider, Recipient: merger, Body: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	if m.To != merger || route != "" {
		t.Fatalf("a message to the merger went to %s (%q)", m.To, route)
	}
}
