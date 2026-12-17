package gateway

import (
	"testing"
)

// The typed read gives every node its Ref only after the typed cutover. Before
// it, the read is refused, so no caller sees a half-typed graph.
func TestGraphForRefNeedsTheTypedCutover(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	graphSessions(t, s, "shop")
	s.graphRefsOn.Store(false)
	if _, err := s.GraphForRef(nil); err == nil {
		t.Fatal("the typed read ran before the cutover")
	}
	s.graphRefsOn.Store(true)
	g, err := s.GraphForRef(nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Nodes) == 0 {
		t.Fatal("no nodes")
	}
	for _, n := range g.Nodes {
		if n.Ref == nil {
			t.Fatalf("typed node without a Ref: %+v", n)
		}
	}
}
