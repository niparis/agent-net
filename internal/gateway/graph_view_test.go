package gateway

import (
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// graphTestStore creates a store with three projects, one architect and two
// edges, and returns it.
func graphTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := OpenStore(seededStorePath(t, "graph.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	_, err = s.AddProjects("n_test", protocol.ProjectAdd{Projects: []protocol.ProjectEntry{
		{Name: "cogforge", Path: "/w/cogforge"},
		{Name: "tenebrae", Path: "/w/tenebrae"},
		{Name: "shop", Path: "/w/shop"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	graphSessions(t, s, "shop")
	if err := s.AddArchitect("trading-architect", "owner"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ node, attr, value string }{
		{"trading-architect", "maturity", "mature"},
		{"cogforge", "purpose", "Generic document API"},
		{"cogforge", "maturity", "early"},
		{"tenebrae", "maturity", "growing"},
	} {
		if err := s.SetCharter(c.node, c.attr, c.value, "owner"); err != nil {
			t.Fatal(err)
		}
	}
	for _, e := range []protocol.Edge{
		{From: "trading-architect", To: "cogforge", Kind: "deploys", Rule: "normal"},
		{From: "tenebrae", To: "cogforge", Kind: "depends", Rule: "ask"},
	} {
		if err := s.SetEdge(e, "owner"); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func TestGraphViewReturnsNodesChartersAndEdges(t *testing.T) {
	t.Parallel()
	s := graphTestStore(t)
	view, err := s.GraphView("")
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Nodes) != 4 {
		t.Fatalf("%d nodes, want 4: %#v", len(view.Nodes), view.Nodes)
	}
	if len(view.Edges) != 2 {
		t.Fatalf("%d edges, want 2: %#v", len(view.Edges), view.Edges)
	}
	byName := map[string]protocol.Node{}
	for _, n := range view.Nodes {
		byName[n.Name] = n
	}
	if got := byName["cogforge"].Charter.Purpose; got != "Generic document API" {
		t.Fatalf("cogforge purpose %q", got)
	}
	if got := byName["cogforge"].Charter.Maturity; got != "early" {
		t.Fatalf("cogforge maturity %q", got)
	}

}

func TestGraphViewOfOneProjectIsItsNeighbourhood(t *testing.T) {
	t.Parallel()
	s := graphTestStore(t)
	view, err := s.GraphView("cogforge")
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, n := range view.Nodes {
		names[n.Name] = true
	}
	for _, want := range []string{"cogforge", "trading-architect", "tenebrae"} {
		if !names[want] {
			t.Errorf("missing %q in %v", want, names)
		}
	}
	if names["shop"] {
		t.Error("shop has no edge with cogforge and must not be there")
	}
	if len(view.Edges) != 2 {
		t.Fatalf("%d edges, want the 2 that touch cogforge: %#v", len(view.Edges), view.Edges)
	}

}
