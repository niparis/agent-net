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
	parent, err := agentParentQ(s.db, agent)
	if err != nil {
		t.Fatal(err)
	}
	return parent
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
func TestReportsToSetMovesTheParent(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	if err := s.SetEdge(reportsEdge("demo", "other"), "owner"); err != nil {
		t.Fatal(err)
	}
	_, before := lastHistoryID(t, s)
	if err := s.SetEdge(reportsEdge("demo", "cto"), "owner"); err != nil {
		t.Fatalf("moving the parent: %v", err)
	}
	if got := reportsTo(t, s, "demo"); got != "cto" {
		t.Fatalf("demo reports to %q, want cto", got)
	}
	id, after := lastHistoryID(t, s)
	if after != before+1 {
		t.Fatalf("a move wrote %d history rows, want 1", after-before)
	}
	if err := s.GraphUndo(id, "owner"); err != nil {
		t.Fatalf("undo of the move: %v", err)
	}
	if got := reportsTo(t, s, "demo"); got != "other" {
		t.Fatalf("after undo demo reports to %q, want other", got)
	}
	// Undoing the undo moves the parent forward again.
	redo, _ := lastHistoryID(t, s)
	if err := s.GraphUndo(redo, "owner"); err != nil {
		t.Fatalf("undo of the undo: %v", err)
	}
	if got := reportsTo(t, s, "demo"); got != "cto" {
		t.Fatalf("after redo demo reports to %q, want cto", got)
	}
}

// A move keeps the other tree rules: no cycle, and no parent that is a merger.
func TestReportsToMoveKeepsTheTreeRules(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	for _, e := range []protocol.Edge{reportsEdge("demo", "other"), reportsEdge("other", "cto")} {
		if err := s.SetEdge(e, "owner"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetEdge(reportsEdge("other", "demo"), "owner"); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("a cycle through a move was accepted: %v", err)
	}
	if got := reportsTo(t, s, "other"); got != "cto" {
		t.Fatalf("a refused move changed the parent to %q", got)
	}
}

// The one-parent rule still holds for a writer that is not an explicit
// edge_set: undoing a removal must not add a second parent.
func TestReportsToUndoKeepsOneParent(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	if err := s.SetEdge(reportsEdge("demo", "other"), "owner"); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveEdge(reportsEdge("demo", "other"), "owner"); err != nil {
		t.Fatal(err)
	}
	removal, _ := lastHistoryID(t, s)
	if err := s.SetEdge(reportsEdge("demo", "cto"), "owner"); err != nil {
		t.Fatal(err)
	}
	if err := s.GraphUndo(removal, "owner"); err == nil || !strings.Contains(err.Error(), "already reports to") {
		t.Fatalf("undo added a second parent: %v", err)
	}
	if got := reportsTo(t, s, "demo"); got != "cto" {
		t.Fatalf("demo reports to %q, want cto", got)
	}
}

func TestReportsToRefusesACycle(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	for _, e := range []protocol.Edge{reportsEdge("demo", "other"), reportsEdge("other", "cto")} {
		if err := s.SetEdge(e, "owner"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetEdge(reportsEdge("cto", "demo"), "owner"); err == nil {
		t.Fatal("a cycle was accepted")
	}
}

// The typed read carries the tree on each Agent node (reports_to), so a
// reports_to edge never shows as a graph edge or adds an implicit node.
func TestReportsToStaysOutOfTheGraphReads(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	if err := s.SetEdge(reportsEdge("cto", protocol.OrgRoot), "owner"); err != nil {
		t.Fatal(err)
	}
	for _, typed := range []bool{false, true} {
		var g protocol.Graph
		var err error
		if typed {
			g, err = s.GraphForRef(nil)
		} else {
			g, err = s.Graph()
		}
		if err != nil {
			t.Fatalf("typed=%v: %v", typed, err)
		}
		for _, e := range g.Edges {
			if e.Kind == protocol.EdgeReportsTo {
				t.Fatalf("typed=%v: graph shows %+v", typed, e)
			}
		}
		for _, n := range g.Nodes {
			if n.Name == protocol.OrgRoot {
				t.Fatalf("typed=%v: graph shows a node for the root: %+v", typed, n)
			}
		}
	}
}

func TestEdgeSetReturnsTheStoredEdge(t *testing.T) {
	s := teamStore(t)
	g := &Gateway{store: s}
	raw, _ := json.Marshal(map[string]string{"from": "demo", "to": protocol.OrgRoot, "kind": protocol.EdgeReportsTo})
	out, err := g.handle(context.Background(), typedNode("n"), "edge.set", raw)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(out)
	var got struct {
		OK   bool `json:"ok"`
		Edge struct {
			From protocol.GraphRef `json:"from"`
			To   protocol.GraphRef `json:"to"`
			Kind string            `json:"kind"`
			Rule string            `json:"rule"`
		} `json:"edge"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("%s: %v", b, err)
	}
	if !got.OK || got.Edge.From != (protocol.GraphRef{Kind: "agent", ID: "demo"}) ||
		got.Edge.To != (protocol.GraphRef{Kind: "special", ID: protocol.OrgRoot}) ||
		got.Edge.Kind != protocol.EdgeReportsTo || got.Edge.Rule != "normal" {
		t.Fatalf("edge.set answered %s", b)
	}
}

// One Agent with three sessions, one of them its lead session: the homelab
// pattern. lead_set stores the session on the Agent and answers the row.
func TestLeadSetStoresTheAgentLeadSession(t *testing.T) {
	s := teamStore(t)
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

// addLeadSessionCopyColumns restores the two copy columns on a store that the
// drop migration already cleaned. The repo fold drops repo_leads too, so it is
// created again first. It shapes a store as an older gateway left it, so a
// rewind replays the copy migrations against the copies.
func addLeadSessionCopyColumns(t *testing.T, s *Store) {
	t.Helper()
	if _, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS repo_leads (repo_id TEXT PRIMARY KEY REFERENCES repos(id), agent_id TEXT REFERENCES agents(id))`); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"repo_leads", "teams"} {
		var has int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name='lead_session'`, table).Scan(&has); err != nil {
			t.Fatal(err)
		}
		if has == 0 {
			if _, err := s.db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN lead_session TEXT`); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// mergerRig registers a merger the way merger_start does.
func mergerRig(t *testing.T) (*Store, string) {
	t.Helper()
	s := teamStore(t)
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

// A store from before the drop keeps the pin it had in its copies, then loses
// the copy columns. StoredLead reads the Agent for a Repo and a Team.
func TestLeadSessionCopyMigrationDropsTheColumns(t *testing.T) {
	s := teamStore(t)
	lead := sessionID(t, s, "n-demo")
	teamWrite(t, s, protocol.TeamWrite{Action: "create", ID: "alpha", Name: "Alpha", Owner: &protocol.GraphRef{Kind: "agent", ID: "demo"}})
	addLeadSessionCopyColumns(t, s)
	for _, q := range []string{
		`INSERT INTO repo_leads(repo_id,agent_id,lead_session) VALUES('demo','demo','` + lead + `')`,
		`UPDATE teams SET lead_session='` + lead + `' WHERE id='alpha'`,
		`UPDATE agents SET lead_session=NULL WHERE id='demo'`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	rewindOrgTree(t, s)
	if got := agentLeadSession(t, s, "demo"); got != lead {
		t.Fatalf("agents.lead_session=%q after the upgrade, want the copy's %q", got, lead)
	}
	for _, table := range []string{"repo_leads", "teams"} {
		var has int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name='lead_session'`, table).Scan(&has); err != nil {
			t.Fatal(err)
		}
		if has != 0 {
			t.Fatalf("%s.lead_session still exists after the migration", table)
		}
	}
	for _, ref := range []protocol.GraphRef{{Kind: "repo", ID: "demo"}, {Kind: "team", ID: "alpha"}} {
		out, err := s.StoredLead(ref)
		if err != nil || out.Agent != "demo" || out.LeadSession != lead {
			t.Fatalf("StoredLead(%s %s)=%+v %v, want demo %q", ref.Kind, ref.ID, out, err, lead)
		}
	}
}

// A copy that disagrees with its Agent stops the migration: the gateway does
// not throw the pin away, and the columns stay so the row can be fixed.
func TestLeadSessionCopyMigrationRefusesMismatch(t *testing.T) {
	s := teamStore(t)
	kept := sessionID(t, s, "n-demo")
	stale := sessionID(t, s, "n-other")
	teamWrite(t, s, protocol.TeamWrite{Action: "create", ID: "alpha", Name: "Alpha", Owner: &protocol.GraphRef{Kind: "agent", ID: "demo"}})
	addLeadSessionCopyColumns(t, s)
	for _, q := range []string{
		`INSERT INTO repo_leads(repo_id,agent_id,lead_session) VALUES('demo','demo','` + kept + `')`,
		`UPDATE teams SET lead_session='` + stale + `' WHERE id='alpha'`,
		`UPDATE agents SET lead_session=NULL WHERE id='demo'`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	err := rewindOrgTreeErr(t, s)
	if err == nil || !strings.Contains(err.Error(), "lead session") {
		t.Fatalf("migration with a mismatched copy returned %v, want a refusal that names the lead session", err)
	}
	for _, table := range []string{"repo_leads", "teams"} {
		var has int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name='lead_session'`, table).Scan(&has); err != nil {
			t.Fatal(err)
		}
		if has == 0 {
			t.Fatalf("%s.lead_session was dropped after a refusal", table)
		}
	}
}

// orgFixture is a store shaped like the live gateway before the org tree:
// four Teams (one without a lead), repo_leads rows with and without a lead
// session, an Agent working in a Repo it does not own, a merger that runs as
// the Repo's Agent, the CTO and the chief of staff.
func orgFixture(t *testing.T) (*Store, map[string]string) {
	t.Helper()
	s := teamStore(t)
	ids, node := graphSessions(t, s, "agent-net", "tools", "homelab-agent", "infra", "finget", "tenebrae", "chief-of-staff", "solo", "misc")
	for _, native := range []string{"h2", "h3"} {
		id, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: native, Repo: protocol.RepoInfo{Root: "/w/homelab-agent", Project: "homelab-agent"}})
		if err != nil {
			t.Fatal(err)
		}
		ids[native] = id
	}
	for native, project := range map[string]string{"merge": "agent-net", "visit": "solo"} {
		id, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: native, Repo: protocol.RepoInfo{Root: "/w/" + project, Project: project}})
		if err != nil {
			t.Fatal(err)
		}
		ids[native] = id
	}
	worker, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "w", Worker: &protocol.WorkerInfo{ID: "w_1", Owner: ids["agent-net"]}})
	if err != nil {
		t.Fatal(err)
	}
	ids["worker"] = worker
	if ids["cto"], err = s.RegisterCTOSession(node); err != nil {
		t.Fatal(err)
	}
	if err := s.AddArchitect("helper", "owner"); err != nil {
		t.Fatal(err)
	}
	agent := func(id string) *protocol.GraphRef { return &protocol.GraphRef{Kind: "agent", ID: id} }
	repo := func(id string) *protocol.GraphRef { return &protocol.GraphRef{Kind: "repo", ID: id} }
	for _, w := range []protocol.TeamWrite{
		{Action: "create", ID: "core", Name: "Core", Owner: agent("agent-net")},
		{Action: "membership", ID: "core", Member: repo("tools")},
		{Action: "membership", ID: "core", Member: agent("helper")},
		{Action: "create", ID: "ops", Name: "Ops", Owner: agent("homelab-agent")},
		{Action: "membership", ID: "ops", Member: repo("infra")},
		{Action: "create", ID: "trade", Name: "Trade", Owner: agent("finget")},
		{Action: "membership", ID: "trade", Member: repo("tenebrae")},
		{Action: "create", ID: "loose", Name: "Loose"},
		{Action: "membership", ID: "loose", Member: repo("misc")},
	} {
		teamWrite(t, s, w)
	}
	if err := s.AddArchitect("visitor", "owner"); err != nil {
		t.Fatal(err)
	}
	// Today's rows, written as the old code wrote them.
	addLeadSessionCopyColumns(t, s)
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE sessions SET agent_id='visitor' WHERE id=?`, []any{ids["visit"]}},
		// h2 and h3 held the lead Agent, as the old code let them.
		{`UPDATE sessions SET agent_id='homelab-agent' WHERE id IN (?,?)`, []any{ids["h2"], ids["h3"]}},
		{`INSERT INTO repo_leads(repo_id,agent_id,lead_session) VALUES('homelab-agent','homelab-agent',?),('agent-net','agent-net',NULL)`, []any{ids["h2"]}},
		{`UPDATE repos SET lead_agent_id='homelab-agent' WHERE id='homelab-agent'`, nil},
		{`UPDATE repos SET lead_agent_id='agent-net' WHERE id='agent-net'`, nil},
		{`UPDATE teams SET lead_session=? WHERE id='ops'`, []any{ids["h2"]}},
		{`UPDATE repos SET merger_node=?,merger_session=? WHERE id='agent-net'`, []any{node, ids["merge"]}},
		{`INSERT INTO gateway_state(key,value,updated_at) VALUES('chief_session',?,0)`, []any{ids["chief-of-staff"]}},
	} {
		if _, err := s.db.Exec(q.sql, q.args...); err != nil {
			t.Fatalf("%s: %v", q.sql, err)
		}
	}
	return s, ids
}

// rewindOrgTree puts the store back to the release before the org tree and
// runs the migrations again.
func rewindOrgTree(t *testing.T, s *Store) {
	t.Helper()
	if err := rewindOrgTreeErr(t, s); err != nil {
		t.Fatal(err)
	}
}

func rewindOrgTreeErr(t *testing.T, s *Store) error {
	t.Helper()
	version := migrationVersion(t, orgTreeMarker)
	for _, q := range []string{
		`DELETE FROM graph_edges WHERE kind='reports_to'`,
		`ALTER TABLE agents DROP COLUMN lead_session`,
		`ALTER TABLE sessions DROP COLUMN started_by`,
		`DELETE FROM gateway_state WHERE key='` + orgTreeBuiltKey + `'`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if _, err := s.db.Exec(`DELETE FROM schema_version WHERE version>=?`, version); err != nil {
		t.Fatal(err)
	}
	return replayMigrations(t, s)
}

func TestOrgTreeMigrationBuildsTheTreeFromTodaysData(t *testing.T) {
	s, ids := orgFixture(t)
	rewindOrgTree(t, s)
	for agent, parent := range map[string]string{
		"cto":              protocol.OrgRoot,
		"chief-of-staff":   protocol.OrgRoot,
		"helper":           "agent-net",
		"tools":            "agent-net",
		"infra":            "homelab-agent",
		"tenebrae":         "finget",
		"agent-net":        "cto",
		"homelab-agent":    "cto",
		"finget":           "cto",
		"visitor":          "solo",
		"misc":             "",
		"solo":             "cto",
		"agent-net-merger": "agent-net",
	} {
		if got := reportsTo(t, s, agent); got != parent {
			t.Errorf("%s reports to %q, want %q", agent, got, parent)
		}
	}
	var lead, mergerAgent, role string
	if err := s.db.QueryRow(`SELECT (SELECT lead_session FROM agents WHERE id='homelab-agent'),
		(SELECT agent_id FROM sessions WHERE id=?),(SELECT role FROM agents WHERE id='agent-net-merger')`, ids["merge"]).Scan(&lead, &mergerAgent, &role); err != nil {
		t.Fatal(err)
	}
	if lead != ids["h2"] || mergerAgent != "agent-net-merger" || role != "merger" {
		t.Fatalf("lead_session=%q merger agent=%q role=%q", lead, mergerAgent, role)
	}
	for key, want := range map[string]string{"merge": protocol.StartedByAgentNet, "worker": protocol.StartedByAgentNet,
		"cto": protocol.StartedByAgentNet, "solo": protocol.StartedByOwner, "h3": protocol.StartedByOwner} {
		var got string
		if err := s.db.QueryRow(`SELECT started_by FROM sessions WHERE id=?`, ids[key]).Scan(&got); err != nil || got != want {
			t.Errorf("%s started_by=%q, want %q (%v)", key, got, want, err)
		}
	}
	a, ok, err := s.Agent(ids["merge"])
	if err != nil || !ok || a.RepoLead {
		t.Fatalf("the merger still counts as repo lead: %+v %v", a, err)
	}
}

func TestOrgTreeMigrationRunsOnce(t *testing.T) {
	s, _ := orgFixture(t)
	rewindOrgTree(t, s)
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := buildOrgTreeOnceTx(tx, s.now().UnixNano()); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var stored int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM graph_edges WHERE kind='reports_to'`).Scan(&stored); err != nil || stored != 0 {
		t.Fatalf("stored reports_to=%d err=%v, want 0", stored, err)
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
