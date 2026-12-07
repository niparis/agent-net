package gateway

import (
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// A session with a background task is read in the graph as its full text, never
// as the word "shell". The agent graph read and the owner's graph share this.
func TestGraphReadShowsBackgroundTaskAsText(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	ids, _ := graphSessions(t, s, "cogforge")
	busyStatus(t, s, ids["cogforge"], "shell")
	s.graphRefsOn.Store(true)
	g, err := s.GraphForRef(nil)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, n := range g.Nodes {
		for _, sess := range n.Sessions {
			if sess.ID != ids["cogforge"] {
				continue
			}
			found = true
			if want := protocol.StatusText("shell"); sess.Status != want {
				t.Fatalf("graph status %q, want %q", sess.Status, want)
			}
		}
	}
	if !found {
		t.Fatalf("the session is not in the graph: %+v", g.Nodes)
	}
}
