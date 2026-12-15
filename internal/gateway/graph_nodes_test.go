package gateway

import (
	"reflect"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// A bare agent name is not an architect node: after the legacy kind was
// removed, its charter makes a plain component row.
func TestBareAgentNameIsNotAnArchitectNode(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	if err := s.AddNode("designer", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetCharter("designer", "purpose", "Own the design", "owner"); err != nil {
		t.Fatal(err)
	}
	nodes, err := s.graphNodes()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, n := range nodes {
		if n.Kind == "architect" {
			t.Fatalf("an architect node remains: %+v", n)
		}
		if n.Name == "designer" {
			found = true
			if n.Kind != "component" {
				t.Fatalf("designer node: %+v", n)
			}
		}
	}
	if !found {
		t.Fatal("designer node missing")
	}
}

// projectNode makes a component node named name, with the implicit agent and
// repo the project triggers give every project.
func projectNode(t testing.TB, s *Store, name string) {
	t.Helper()
	if _, err := s.AddProjects("n_test", protocol.ProjectAdd{Projects: []protocol.ProjectEntry{{Name: name, Path: "/w/" + name}}}); err != nil {
		t.Fatal(err)
	}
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
