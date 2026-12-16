package gateway

import (
	"context"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// graphTestStore creates a store with three projects, one agent and two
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
	if err := s.AddNode("trading-architect", "owner"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ node, attr, value string }{
		{"trading-architect", "purpose", "Trades"},
		{"cogforge", "purpose", "Generic document API"},
		{"tenebrae", "purpose", "Research"},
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

// TestVisibleGraphReturnsNodesChartersAndEdges reads the owner's graph: every
// visible node with its charter, and the edges between them.
func TestVisibleGraphReturnsNodesChartersAndEdges(t *testing.T) {
	t.Parallel()
	s := graphTestStore(t)
	view, err := s.visibleGraph(false)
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
}

// query.graph was the TUI's map read. The Graph tab is gone, so the gateway no
// longer serves the frame.
func TestQueryGraphFrameIsRetired(t *testing.T) {
	t.Parallel()
	s := graphTestStore(t)
	g := &Gateway{store: s}
	if _, err := g.handle(context.Background(), &nodeConn{id: "n_test"}, "query.graph", []byte(`{}`)); err == nil {
		t.Fatal("the gateway still answers query.graph")
	}
}
