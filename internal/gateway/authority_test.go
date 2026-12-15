package gateway

import (
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// governs is gone: no edge, no mode, no tool, no group right, no guidance.
func TestGovernsIsGone(t *testing.T) {
	t.Parallel()
	s := typedStore(t)
	for _, e := range []protocol.Edge{
		{From: "demo", To: "other", Kind: "governs", Mode: "owner"},
		{From: "demo", To: "other", Kind: "depends", Mode: "owner"},
	} {
		if err := s.SetEdge(e, "owner"); err == nil {
			t.Fatalf("edge %+v accepted", e)
		}
	}
	if err := s.SetEdge(protocol.Edge{From: "demo", To: "other", Kind: "depends", Rule: "normal"}, "owner"); err != nil {
		t.Fatalf("plain depends edge: %v", err)
	}
}
