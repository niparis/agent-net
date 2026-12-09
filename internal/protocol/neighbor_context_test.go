package protocol

import (
	"fmt"
	"strings"
	"testing"
)

func TestNeighborCharters(t *testing.T) {
	g := Graph{Nodes: []Node{{Name: "app"}, {Name: "ops", Charter: Charter{Accepts: "deploys", Refuses: "manual changes"}}}, Edges: []Edge{{From: "ops", To: "app", Kind: "deploys"}}}
	want := "ops: accepts deploys; refuses manual changes; ask it for those"
	if got := NeighborCharters(g, "app"); !strings.Contains(got, want) {
		t.Fatalf("got %q", got)
	}
	if got := NeighborCharters(g, "other"); got != "" {
		t.Fatalf("unexpected %q", got)
	}
	// The per-turn context names neighbours only; the worker brief keeps
	// their charters.
	if got := NodeContext(g, "app"); strings.Contains(got, want) {
		t.Fatalf("per-turn context carries a neighbour's charter: %q", got)
	}
}

func TestNeighborCharterCaps(t *testing.T) {
	g := Graph{Nodes: []Node{{Name: "app"}}}
	for i := 0; i < 12; i++ {
		name := fmt.Sprintf("node%02d", i)
		g.Nodes = append(g.Nodes, Node{Name: name, Charter: Charter{Accepts: strings.Repeat("a", 500), Refuses: strings.Repeat("b", 500)}})
		g.Edges = append(g.Edges, Edge{From: "app", To: name, Kind: "depends"})
	}
	got := NeighborCharters(g, "app")
	if len(got) > 1500 || strings.Count(got, "ask it for those") != 8 {
		t.Fatalf("length %d lines %d", len(got), strings.Count(got, "ask it for those"))
	}
	for _, line := range strings.Split(got, "\n") {
		if len([]rune(line)) > 160 {
			t.Fatalf("long line: %d", len([]rune(line)))
		}
	}
}

func TestNeighborChartersLeaveOutEmptyFields(t *testing.T) {
	g := Graph{
		Nodes: []Node{
			{Name: "app"},
			{Name: "blank", Charter: Charter{Purpose: "has a charter but no accepts or refuses"}},
			{Name: "strict", Charter: Charter{Refuses: "trading when state is uncertain"}},
			{Name: "open", Charter: Charter{Accepts: "bug reports"}},
		},
		Edges: []Edge{{From: "app", To: "blank", Kind: "depends"}, {From: "app", To: "strict", Kind: "depends"}, {From: "app", To: "open", Kind: "depends"}},
	}
	want := "open: accepts bug reports; ask it for those\nstrict: refuses trading when state is uncertain; ask it for those"
	if got := NeighborCharters(g, "app"); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestConsumerRuleOnlyForANodeSomethingDependsOn(t *testing.T) {
	g := Graph{
		Nodes: []Node{
			{Name: "lib", Charter: Charter{Maturity: "growing - shared."}},
			{Name: "app", Charter: Charter{Maturity: "growing - product."}},
		},
		Edges: []Edge{{From: "lib", To: "app", Kind: "depends"}},
	}
	const rule = "judge requests from consumers by the charter"
	if got := NodeContext(g, "lib"); strings.Contains(got, rule) {
		t.Fatalf("a node with no consumers got the consumer rule:\n%s", got)
	}
	if got := NodeContext(g, "app"); !strings.Contains(got, rule) {
		t.Fatalf("a node with a consumer lacks the consumer rule:\n%s", got)
	}
}
