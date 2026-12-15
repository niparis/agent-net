package gateway

import (
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestAgentCharterAndFallback(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	_, id := sessionWithDescription(t, s, "fallback description")
	a, ok, err := s.Agent(id)
	if err != nil || !ok || a.Charter.Purpose != "fallback description" || !a.Charter.PurposeFallback {
		t.Fatalf("fallback: %+v %v", a, err)
	}
	if err := s.SetCharter("p", "purpose", "ask first", "owner"); err != nil {
		t.Fatal(err)
	}
	a, _, err = s.Agent(id)
	if err != nil || a.Charter.Purpose != "ask first" || a.Charter.PurposeFallback {
		t.Fatalf("purpose: %+v %v", a.Charter, err)
	}
	long := strings.Repeat("é", 310)
	if err := s.SetCharter("p", "purpose", long, "owner"); err != nil {
		t.Fatal(err)
	}
	a, _, err = s.Agent(id)
	if err != nil || a.Charter.Purpose != long || a.Charter.PurposeFallback {
		t.Fatalf("get: %+v %v", a.Charter, err)
	}
	list, err := s.Agents(protocol.QueryAgents{})
	if err != nil || len(list) != 1 {
		t.Fatalf("list: %+v %v", list, err)
	}
	if len([]rune(list[0].Charter.Purpose)) != 300 {
		t.Fatalf("list field length: %q", list[0].Charter.Purpose)
	}
	g, err := s.Graph()
	if err != nil || len(g.Nodes) != 1 || g.Nodes[0].Charter.Purpose != long {
		t.Fatalf("graph: %+v %v", g, err)
	}
}
