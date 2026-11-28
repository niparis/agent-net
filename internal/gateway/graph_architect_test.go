package gateway

import (
	"reflect"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// createGraphNodesSQL is the table the fold drops, as the shipped migration
// made it. A test of a step that names it makes it first.
const createGraphNodesSQL = `CREATE TABLE graph_nodes (name TEXT PRIMARY KEY, kind TEXT NOT NULL, created_at INTEGER NOT NULL)`

func nodeKinds(t testing.TB, s *Store) map[string]string {
	t.Helper()
	nodes, err := s.graphNodes()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, n := range nodes {
		out[n.Name] = n.Kind
	}
	return out
}

// A repo with a charter value or an edge still shows, and a repo with neither
// and no folder does not.
func TestGraphNodesAreTheReposWithACharterOrAnEdge(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	mustExec(t, s, `INSERT INTO agents(id,display_name,role,created_at,updated_at,tombstone) VALUES('a','a','',1,1,0),('b','b','',1,1,0),('c','c','',1,1,0)`)
	mustExec(t, s, `INSERT INTO repos(id,display_name,created_at,updated_at,lead_agent_id) VALUES('a','a',11,1,'a'),('b','b',12,1,'b'),('c','c',13,1,'c')`)
	mustExec(t, s, `INSERT INTO charter_values VALUES('repo','a','purpose','x',1,'owner')`)
	mustExec(t, s, `INSERT INTO graph_edges(source,target,kind,mode,rule) VALUES('b','a','depends','','normal')`)
	nodes, err := s.graphNodes()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, n := range nodes {
		got[n.Name] = n.CreatedAt
	}
	want := map[string]int64{"a": 11, "b": 0}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("nodes %v, want %v (a: charter, creation time from repos; b: edge, implicit)", got, want)
	}
}

// A repo is a node because it has a session, not because the store wrote a
// charter value for it. A written value would be hidden data in the owner's
// charter (decision 0163), and the owner's own first value would collide.
func TestRegisteringASessionInANewRepoWritesNoCharterValue(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	graphSessions(t, s, "fresh")
	var n int
	// The CTO's default charter is an agent-level value that a migration seeds.
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM charter_values WHERE level='repo'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("registering a session wrote %d repo charter values", n)
	}
	nodes, err := s.graphNodes()
	if err != nil || len(nodes) != 1 || nodes[0].Name != "fresh" || nodes[0].Kind != "component" {
		t.Fatalf("nodes = %+v, %v; want the repo as a component", nodes, err)
	}
	if err := s.SetNodeSetting("fresh", protocol.SettingLoopEvery, "4h", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM charter_values WHERE level='repo'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("a node setting wrote %d repo charter values, %v", n, err)
	}
}

// An agent made with the role architect after the cutover is a legacy
// architect: it is a node, and its name guards a project of the same name.
func TestAnAgentWithTheRoleArchitectIsAnArchitectNode(t *testing.T) {
	t.Parallel()
	s := teamStore(t)
	if err := s.GraphLifecycle("agent.create", protocol.GraphLifecycleRequest{Name: "planner", Role: "architect"}, "owner", false); err != nil {
		t.Fatal(err)
	}
	if got := nodeKinds(t, s)["planner"]; got != "architect" {
		t.Fatalf("kind %q", got)
	}
	if err := s.GraphLifecycle("repo.create", protocol.GraphLifecycleRequest{Name: "planner"}, "owner", false); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := s.db.QueryRow(`SELECT id FROM repos WHERE id LIKE 'planner%'`).Scan(&id); err != nil || id != "planner~repo" {
		t.Fatalf("a new repo named like an architect keeps its own id: %q %v", id, err)
	}
}
