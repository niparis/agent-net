package gateway

import (
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestEdgeKindsMetadata(t *testing.T) {
	t.Parallel()
	s, err := OpenStore(seededStorePath(t, "edge-kinds.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, n := range []string{"a", "b"} {
		if err := s.AddArchitect(n, "owner"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetEdge(protocol.Edge{From: "a", To: "b", Kind: "depends", Rule: "normal"}, "owner"); err != nil {
		t.Fatal(err)
	}
	var source, target string
	if err := s.db.QueryRow(`SELECT source_kind,target_kind FROM graph_edges WHERE source='a' AND target='b'`).Scan(&source, &target); err != nil {
		t.Fatal(err)
	}
	if source != "repo" || target != "repo" {
		t.Fatalf("kinds %q %q", source, target)
	}
	if err := s.db.QueryRow(`SELECT source_kind,target_kind FROM graph_history WHERE type='edge' ORDER BY id DESC LIMIT 1`).Scan(&source, &target); err != nil {
		t.Fatal(err)
	}
	if source != "repo" || target != "repo" {
		t.Fatalf("history kinds %q %q", source, target)
	}
}
