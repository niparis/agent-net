package tui

import (
	"fmt"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/niparis/agent-net/internal/protocol"
)

// graphListFixture is a small org: the CTO on top, a repo lead with one agent
// and two repos under it, and a repo with no lead. Repos are keyed by their
// ID, so the tests name rows directly.
func graphListFixture() protocol.GraphView {
	live := func(id, status string) []protocol.GraphSession {
		return []protocol.GraphSession{{ID: id, Name: id, Status: status}}
	}
	lead := &protocol.GraphRef{Kind: "agent", ID: "lead"}
	return protocol.GraphView{
		Nodes: []protocol.Node{
			{Name: protocol.CTONodeName, Kind: "cto"},
			{Name: "lead", Kind: "agent", Ref: &protocol.GraphRef{Kind: "agent", ID: "lead"}, Sessions: live("s-lead", "idle")},
			{Name: "merger", Kind: "agent", Ref: &protocol.GraphRef{Kind: "agent", ID: "merger"}, ReportsTo: "lead", Sessions: live("s-merger", "busy")},
			{Name: "project-alpha", Kind: "component", Ref: &protocol.GraphRef{Kind: "repo", ID: "project-alpha"}, Lead: lead, Sessions: live("s-alpha", "busy")},
			{Name: "project-beta", Kind: "component", Ref: &protocol.GraphRef{Kind: "repo", ID: "project-beta"}, Lead: lead, Sessions: live("s-beta", "idle")},
			{Name: "project-gamma", Kind: "component", Ref: &protocol.GraphRef{Kind: "repo", ID: "project-gamma"}, Sessions: live("s-gamma", "idle")},
		},
		Edges: []protocol.Edge{
			{From: "project-alpha", To: "project-beta", Kind: "depends", Rule: "ask"},
		},
	}
}

// graphListModel opens the Graph tab on the org fixture at a fixed size.
func graphListModel(w, h int) Model {
	m := mapModel(w, h, graphListFixture())
	m.applyMap(mapMsg{view: graphListFixture(), at: t0})
	m.tab = graphTab
	return m
}

// The list follows the org pyramid: the CTO on top, a lead under it, the
// agents and repos under the lead, then a repo with no lead under the CTO.
func TestGraphListRowsFollowTheOrgPyramid(t *testing.T) {
	m := graphListModel(120, 34)
	want := []struct {
		name  string
		depth int
	}{{"CTO", 0}, {"lead", 1}, {"merger", 2}, {"project-alpha", 2}, {"project-beta", 2}, {"project-gamma", 1}}
	rows := m.graphRows()
	if len(rows) != len(want) {
		t.Fatalf("got %d rows, want %d", len(rows), len(want))
	}
	for i, r := range rows {
		if got := m.graphName(r.key); got != want[i].name || r.depth != want[i].depth {
			t.Fatalf("row %d is %s at depth %d, want %s at depth %d", i, got, r.depth, want[i].name, want[i].depth)
		}
	}
}

func TestGraphListUpAndDownMoveTheSelection(t *testing.T) {
	m := graphListModel(120, 34)
	m.mp.selected = protocol.CTONodeName
	m = keys(m, "down")
	if got := m.graphName(m.mp.selected); got != "lead" {
		t.Fatalf("down selected %s, want lead", got)
	}
	m = keys(m, "down")
	if got := m.graphName(m.mp.selected); got != "merger" {
		t.Fatalf("second down selected %s, want merger", got)
	}
	m = keys(m, "up")
	if got := m.graphName(m.mp.selected); got != "lead" {
		t.Fatalf("up selected %s, want lead", got)
	}
	m = keys(m, "up", "up", "up")
	if got := m.graphName(m.mp.selected); got != "CTO" {
		t.Fatalf("up past the top selected %s, want CTO", got)
	}
}

func TestGraphListEnterOpensTheInspectorCard(t *testing.T) {
	m := graphListModel(120, 34)
	m.mp.selected = "project-alpha"
	m = keys(m, "down")
	m = keys(m, "enter")
	if !m.mapOn || m.mp.selected != "project-beta" {
		t.Fatalf("enter: mapOn=%v selected=%q, want the card for project-beta", m.mapOn, m.mp.selected)
	}
}

func TestGraphListCharterKeyOpensCharterForm(t *testing.T) {
	m := graphListModel(120, 34)
	m.mp.selected = "project-beta"
	m = keys(m, "e")
	if m.mode != modeCharterForm || m.charterForm.scope != "project-beta" {
		t.Fatalf("e: mode=%v scope=%q, want the charter form for project-beta", m.mode, m.charterForm.scope)
	}
}

// The selected row's card sits beside the list and names its edges and rules.
func TestGraphListCardShowsTheSelectedEdgesAndTheirRules(t *testing.T) {
	m := graphListModel(120, 34)
	m.mp.selected = "project-alpha"
	plain := ansi.Strip(m.testView())
	if !strings.Contains(plain, "project-beta") || !strings.Contains(plain, "depends ask") {
		t.Fatalf("card for project-alpha lacks its edge and rule:\n%s", plain)
	}
}

func TestGraphListGoldens(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		m := graphListModel(size[0], size[1])
		m.mp.selected = "project-alpha"
		golden(t, fmt.Sprintf("graph_%dx%d", size[0], size[1]), m.testView())
	}
}

// graphFixture is a flat network of projects with one architect and a few
// edges. graphModel opens the Graph tab on it.
func graphFixture() protocol.GraphView {
	var v protocol.GraphView
	for i := 0; i < 15; i++ {
		n := protocol.Node{Name: fmt.Sprintf("project-%02d", i), Kind: "component"}
		if i == 0 {
			n.Name = "architect"
			n.Kind = "architect"
		}
		if i < 6 {
			n.SessionCount = 1
			n.Sessions = []protocol.GraphSession{{ID: fmt.Sprintf("session-%d", i), Status: "idle"}}
		}
		if i == 1 {
			n.Sessions[0].Status = "busy"
		}
		v.Nodes = append(v.Nodes, n)
	}
	v.Edges = []protocol.Edge{{From: "architect", To: "project-01", Kind: "deploys"}, {From: "project-01", To: "project-02", Kind: "depends"}, {From: "project-02", To: "project-03", Kind: "deploys"}, {From: "*", To: "project-03", Kind: "depends"}, {From: "project-03", To: "project-04", Kind: "depends"}, {From: "project-04", To: "project-05", Kind: "depends"}}
	return v
}
func graphModel(w, h int) Model {
	m := mapModel(w, h, graphFixture())
	m.applyMap(mapMsg{view: graphFixture(), at: t0})
	m.tab = graphTab
	return m
}
