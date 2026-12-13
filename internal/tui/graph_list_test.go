package tui

import (
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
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

// graphOrgFixture is the owner's org as the typed Graph sends it (AutoTyped):
// the CTO and the chief of staff report to the owner; two repo leads report to
// the CTO; a connected app's bot is an agent with role bot; three repos have no
// lead. Agent IDs are the keys the gateway uses, so the test runs the same path
// as the live list.
func graphOrgFixture() protocol.GraphView {
	agent := func(id string) *protocol.GraphRef { return &protocol.GraphRef{Kind: "agent", ID: id} }
	repo := func(id string) *protocol.GraphRef { return &protocol.GraphRef{Kind: "repo", ID: id} }
	live := func(id string) []protocol.GraphSession {
		return []protocol.GraphSession{{ID: id, Name: id, Status: "idle"}}
	}
	return protocol.GraphView{
		Nodes: []protocol.Node{
			{Name: "agent-net-lead", Kind: "agent", Ref: agent("agent-net-lead"), ReportsTo: "cto", Sessions: live("s-anl")},
			{Name: "CTO", Kind: "agent", Role: "cto", Ref: agent("cto"), ReportsTo: protocol.OrgRoot, Sessions: live("s-cto")},
			{Name: "chief of staff", Kind: "agent", Ref: agent("chief"), ReportsTo: protocol.OrgRoot, Sessions: live("s-chief")},
			{Name: "aod-video lead", Kind: "agent", Ref: agent("aod-video-lead"), ReportsTo: "cto", Sessions: live("s-aod")},
			{Name: "agent-net merger", Kind: "agent", Role: "merger", Ref: agent("agent-net-merger"), ReportsTo: "agent-net-lead", Sessions: live("s-merger")},
			{Name: "aod-video merger", Kind: "agent", Role: "merger", Ref: agent("aod-video-merger"), ReportsTo: "aod-video-lead", Sessions: live("s-aodmerger")},
			{Name: "CTO (Trade)", Kind: "agent", Role: "bot", Ref: agent("trade/cto"), ReportsTo: "cto", Sessions: live("s-bot"), Bot: &protocol.NodeBot{Client: "trade"}},
			{Name: "Trade (Trade)", Kind: "agent", Role: "bot", Ref: agent("trade/trade"), ReportsTo: "aod-video-lead", Sessions: live("s-bot2"), Bot: &protocol.NodeBot{Client: "trade"}},
			{Name: "agent-net", Kind: "component", Ref: repo("agent-net"), Lead: agent("agent-net-lead"), Sessions: live("s-net")},
			{Name: "aod-video", Kind: "component", Ref: repo("aod-video"), Lead: agent("aod-video-lead"), Sessions: live("s-aodrepo")},
			{Name: "gemini", Kind: "component", Ref: repo("gemini"), Sessions: live("s-gemini")},
			{Name: "ai-arch", Kind: "component", Ref: repo("ai-arch"), Sessions: live("s-arch")},
			{Name: "dotfiles", Kind: "component", Ref: repo("dotfiles"), Sessions: live("s-dot")},
		},
		// A merger merges its repo's branches. The merger is also a second agent
		// on the repo, so the repo and its lead stay two rows.
		Edges: []protocol.Edge{
			{FromRef: agent("agent-net-merger"), ToRef: repo("agent-net"), From: "agent-net-merger", To: "agent-net", Kind: "merges", Rule: "normal"},
			{FromRef: agent("aod-video-merger"), ToRef: repo("aod-video"), From: "aod-video-merger", To: "aod-video", Kind: "merges", Rule: "normal"},
		},
	}
}

// The live Graph lists the org pyramid in order: the CTO and the chief of staff
// on top, each repo lead with its agents and repos under it, the connected apps,
// then the repos with no lead. Names do not decide the order: a lead whose name
// sorts before "CTO" still sits under the CTO.
func TestGraphListOrdersTheTypedOrg(t *testing.T) {
	m := mapModel(120, 34, graphOrgFixture())
	m.applyMap(mapMsg{view: graphOrgFixture(), at: t0})
	m.tab = graphTab
	// The chief of staff is a top row, listed above the CTO. A row's children
	// follow it, so the CTO's branch can only come after the CTO: listing the
	// chief between them would make the leads look like the chief's.
	want := []struct {
		label string
		depth int
	}{
		{"chief of staff", 0},
		{"CTO", 0},
		{"agent-net-lead", 1},
		{"agent-net merger", 2},
		{"agent-net", 2},
		{"aod-video lead", 1},
		{"aod-video merger", 2},
		{"aod-video", 2},
		{"⚙ CTO (Trade)", 1},
		{"⚙ Trade (Trade)", 1},
		{"ai-arch", 1},
		{"dotfiles", 1},
		{"gemini", 1},
	}
	rows := m.graphRows()
	var got []string
	for _, r := range rows {
		got = append(got, fmt.Sprintf("%s@%d", graphBotLabel(r.node, m.graphName(r.key)), r.depth))
	}
	if len(rows) != len(want) {
		t.Fatalf("got %d rows, want %d:\n%s", len(rows), len(want), strings.Join(got, "\n"))
	}
	for i, r := range rows {
		if label := graphBotLabel(r.node, m.graphName(r.key)); label != want[i].label || r.depth != want[i].depth {
			t.Fatalf("row %d is %s at depth %d, want %s at depth %d; rows:\n%s", i, label, r.depth, want[i].label, want[i].depth, strings.Join(got, "\n"))
		}
	}
}

func TestGraphChiefSameNameRepoScenario(t *testing.T) {
	v := graphOrgFixture()
	chief := &protocol.GraphRef{Kind: "agent", ID: "chief"}
	lead := &protocol.GraphRef{Kind: "agent", ID: "agent-net-lead"}
	for i := range v.Nodes {
		if v.Nodes[i].Ref != nil && v.Nodes[i].Ref.Kind == "agent" {
			switch v.Nodes[i].Ref.ID {
			case "chief":
				v.Nodes[i].Role = "chief_of_staff"
			case "agent-net-lead":
				v.Nodes[i].Role = "lead"
			}
		}
	}
	v.Nodes = append(v.Nodes,
		protocol.Node{Name: "chief of staff", Kind: "component", Ref: &protocol.GraphRef{Kind: "repo", ID: "chief-of-staff"}, Owner: chief},
		protocol.Node{Name: "agent-net-lead", Kind: "component", Ref: &protocol.GraphRef{Kind: "repo", ID: "agent-net-lead"}, Lead: lead},
	)

	m := mapModel(120, 34, v)
	m.applyMap(mapMsg{view: v, at: t0})
	m = keys(m, "2")
	if m.tab != graphTab {
		t.Fatalf("pressing 2 opened tab %d, want Graph (%d)", m.tab, graphTab)
	}

	logFrame := func(step string) {
		t.Logf("%s\n%s", step, m.testView())
	}
	var failures []string
	logFrame("open: Graph at 120x34")
	rows := m.graphRows()
	if len(rows) == 0 || m.graphName(rows[0].key) != "chief of staff" || rows[0].depth != 0 {
		failures = append(failures, "chief of staff is not the first root row")
	}
	if len(rows) > 0 && (rows[0].node.ReportsTo != protocol.OrgRoot || rows[0].node.Role != "chief_of_staff") {
		failures = append(failures, fmt.Sprintf("folded chief row metadata is reports_to=%q role=%q", rows[0].node.ReportsTo, rows[0].node.Role))
	}

	// Search for the chief, select it, then move down one row.
	m = keys(m, "/", "c", "h", "i", "e", "f")
	logFrame("type: search for chief")
	m = keys(m, "enter", "down")
	logFrame("scroll: move down one row")

	if countGraphRows(m, "chief of staff") != 1 || countGraphRows(m, "agent-net-lead") != 1 {
		failures = append(failures, "same-name agent and repo pairs did not each fold to one row")
	}
	for _, row := range m.graphRows() {
		if m.graphName(row.key) == "agent-net-lead" {
			if row.depth != 1 {
				failures = append(failures, fmt.Sprintf("folded lead row depth = %d, want 1", row.depth))
			}
			if row.node.Role != "lead" {
				failures = append(failures, fmt.Sprintf("folded lead role = %q, want lead", row.node.Role))
			}
		}
	}

	m = send(m, tea.WindowSizeMsg{Width: 80, Height: 24})
	logFrame("resize: 80x24")
	rows = m.graphRows()
	if len(rows) == 0 || m.graphName(rows[0].key) != "chief of staff" || rows[0].depth != 0 {
		failures = append(failures, "chief of staff is not the first root row after resize")
	}
	if len(failures) > 0 {
		t.Fatal(strings.Join(failures, "; "))
	}
}

func countGraphRows(m Model, name string) int {
	count := 0
	for _, row := range m.graphRows() {
		if m.graphName(row.key) == name {
			count++
		}
	}
	return count
}

// A frame is exactly as tall as it was given, with or without rows to list.
func TestGraphListFrameFillsItsHeight(t *testing.T) {
	cases := map[string]protocol.GraphView{"empty": {}, "org": graphOrgFixture()}
	for name, view := range cases {
		m := mapModel(120, 34, view)
		m.applyMap(mapMsg{view: view, at: t0})
		m.tab = graphTab
		for _, w := range []int{80, 120} {
			for h := 8; h <= 30; h++ {
				if got := len(m.graphView(w, h)); got != h {
					t.Fatalf("%s list at %dx%d is %d lines, want %d", name, w, h, got, h)
				}
			}
		}
	}
}

// ctrl+u and ctrl+d scroll the open card only. The list's inline card names
// those keys only once Enter opens it.
func TestGraphListInlineCardNamesNoScrollKeys(t *testing.T) {
	m := graphListModel(80, 24)
	m.mp.selected = "project-alpha"
	inline := ansi.Strip(strings.Join(m.graphView(80, 24), "\n"))
	if strings.Contains(inline, "ctrl+u/d") || strings.Contains(inline, "ctrl+d)") {
		t.Fatalf("inline card names scroll keys it does not use:\n%s", inline)
	}
	m = keys(m, "enter")
	if open := ansi.Strip(m.testView()); !strings.Contains(open, "ctrl+u/ctrl+d scroll") {
		t.Fatalf("open card does not name the keys that scroll it:\n%s", open)
	}
}
