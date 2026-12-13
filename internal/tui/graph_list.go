package tui

import (
	"fmt"
	"sort"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/niparis/agent-net/internal/protocol"
)

// graphWideWidth is the width from which the selected card sits beside the
// list. Narrower, the card takes the rows under the list.
const graphWideWidth = 100

// graphRow is one line of the Graph list: a node and its depth in the org pyramid.
type graphRow struct {
	key   string
	depth int
	node  protocol.Node
}

// graphRows lists the visible nodes in org pyramid order (decision 0205): the
// owner's other agents (the chief of staff) and the CTO on top, then under the
// CTO each repo lead with the agents and repos under it, indented by depth.
// Then come the connected apps and the repos with no lead, both under the CTO.
func (m Model) graphRows() []graphRow {
	byKey := map[string]protocol.Node{}
	var keep []protocol.Node
	for _, n := range m.mapProjectNodes() {
		// A folded row keeps its repo key for selection, but the agent supplies
		// the org position and role used to place that row in the list.
		if agent, ok := m.mp.merged[n.Name]; ok {
			n.ReportsTo, n.Role = agent.ReportsTo, agent.Role
		}
		if m.mp.dormant[n.Name] && !m.mp.showDormant {
			continue
		}
		byKey[n.Name] = n
		keep = append(keep, n)
	}
	cto := ""
	for _, n := range keep {
		if graphIsCTO(n) {
			cto = n.Name
			break
		}
	}
	children := map[string][]string{}
	var roots []string
	for _, n := range keep {
		if parent := m.graphParent(n, cto, byKey); parent == "" {
			roots = append(roots, n.Name)
		} else {
			children[parent] = append(children[parent], n.Name)
		}
	}
	byRank := func(keys []string) {
		sort.SliceStable(keys, func(i, j int) bool {
			a, b := byKey[keys[i]], byKey[keys[j]]
			if ra, rb := graphRank(a), graphRank(b); ra != rb {
				return ra < rb
			}
			return strings.ToLower(m.graphName(keys[i])) < strings.ToLower(m.graphName(keys[j]))
		})
	}
	byRank(roots)
	for _, kids := range children {
		byRank(kids)
	}
	var rows []graphRow
	seen := map[string]bool{}
	var walk func(key string, depth int)
	walk = func(key string, depth int) {
		if seen[key] {
			return
		}
		seen[key] = true
		rows = append(rows, graphRow{key: key, depth: depth, node: byKey[key]})
		for _, kid := range children[key] {
			walk(kid, depth+1)
		}
	}
	for _, key := range roots {
		walk(key, 0)
	}
	// Nodes that reach no top are a cycle in the tree. List them at the top
	// rather than drop them.
	for _, n := range keep {
		walk(n.Name, 0)
	}
	return rows
}

// graphIsCTO is the CTO's node: the CTO agent of the typed Graph, or the fixed
// CTO node of an older read.
func graphIsCTO(n protocol.Node) bool { return n.Role == "cto" || n.Kind == "cto" }

// graphParent is the key of the row a node sits under, or "" for a row at the
// top of the list. The CTO and the owner's other agents sit at the top. A
// connected app sits under the CTO, whoever it acts for. Any other node sits
// under its lead or reports-to agent when that row is listed, and under the CTO
// when it is not. With no CTO listed, that row is at the top.
func (m Model) graphParent(n protocol.Node, cto string, byKey map[string]protocol.Node) string {
	if graphIsCTO(n) || (n.ReportsTo == protocol.OrgRoot && !graphIsBot(n)) {
		return ""
	}
	if !graphIsBot(n) {
		if p := m.graphParentKey(n); p != "" && p != n.Name {
			if _, ok := byKey[p]; ok {
				return p
			}
		}
	}
	return cto
}

// graphRank orders siblings. At the top: the owner's other agents (the chief of
// staff), then the CTO. A row's children follow it, so the chief sits above the
// CTO's branch and stays in view. Under a lead: its agents, then its repos.
// Under the CTO: the leads, the connected apps, then the repos with no lead.
func graphRank(n protocol.Node) int {
	switch {
	case graphIsCTO(n):
		return 1
	case n.ReportsTo == protocol.OrgRoot && !graphIsBot(n):
		return 0
	case graphIsBot(n):
		return 3
	}
	switch graphKindLabel(n) {
	case "agent":
		return 2
	case "repo":
		return 4
	}
	return 5
}

// graphParentKey is the key of the lead a node reports to: an agent's
// reports-to agent, or a repo's lead agent (a lead session resolves to its
// agent). It is "" when the node has no lead in the tree.
func (m Model) graphParentKey(n protocol.Node) string {
	if n.Ref == nil {
		return ""
	}
	switch n.Ref.Kind {
	case "agent":
		if n.ReportsTo == "" || n.ReportsTo == protocol.OrgRoot {
			return ""
		}
		return graphRefKey(&protocol.GraphRef{Kind: "agent", ID: n.ReportsTo})
	case "repo":
		lead := n.Lead
		if lead == nil {
			return ""
		}
		if lead.Kind != "session" {
			return graphRefKey(lead)
		}
		for _, a := range m.snap.Agents {
			if a.SessionID == lead.ID && a.AgentID != "" {
				return graphRefKey(&protocol.GraphRef{Kind: "agent", ID: a.AgentID})
			}
		}
	}
	return ""
}

// graphSelectionStyle is the list's selected row: the same colours as the
// Sessions table's selected row.
var graphSelectionStyle = sSel

func (m Model) graphRowIndex(rows []graphRow) int {
	for i, r := range rows {
		if r.key == m.mp.selected {
			return i
		}
	}
	return -1
}

// selectGraphRow moves the selection by delta rows and stops at the ends.
func (m *Model) selectGraphRow(delta int) {
	rows := m.graphRows()
	if len(rows) == 0 {
		return
	}
	i := m.graphRowIndex(rows)
	if i < 0 {
		i = 0
	} else {
		i = min(max(i+delta, 0), len(rows)-1)
	}
	m.mp.selected = rows[i].key
}

// startGraph opens the Graph tab and refreshes its data without losing the selection.
func (m Model) startGraph() (tea.Model, tea.Cmd) {
	m.tab, m.mapOn, m.focus = graphTab, false, focusSessions
	m.mp.finding = false
	m.uiFilter = ""
	if m.mp.loading {
		return m, nil
	}
	m.mp.loading = true
	return m, m.mapCmd()
}

func (m Model) graphKey(k tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if m.mp.finding {
		switch keyAction(contextGraphFind, k.String()) {
		case "clear or back":
			if m.mp.findQuery != "" {
				m.mp.findQuery = ""
			} else {
				m.mp.finding = false
			}
		case "select match":
			if rows := m.graphRows(); len(rows) > 0 {
				m.mp.selected = rows[0].key
			}
			m.mp.finding, m.mp.findQuery = false, ""
		case "delete text":
			r := []rune(m.mp.findQuery)
			if len(r) > 0 {
				m.mp.findQuery = string(r[:len(r)-1])
			}
		default:
			if k.Text != "" {
				m.mp.findQuery += k.Text
			}
		}
		return m, nil
	}
	key := keyAction(contextGraph, k.String())
	switch key {
	case "help":
		m.openHelp()
	case actQuit:
		m.quitting = true
		return m, tea.Quit
	case "edit charter", "global charter":
		n, ok := m.mapNode(m.mp.selected)
		if key == "global charter" {
			n = protocol.Node{Ref: &protocol.GraphRef{Kind: "global"}}
			ok = true
		}
		if ok {
			m.startCharterForm(n)
			return m, m.charterForm.input.Focus()
		}
	case "dormant":
		m.mp.showDormant = !m.mp.showDormant
		m.applyGraphView()
	case "remove dormant":
		return m.startGraphRemoval(false)
	case "remove all dormant":
		return m.startGraphRemoval(true)
	case "find":
		m.mp.finding, m.mp.findQuery = true, ""
	case "select up", "previous row":
		m.selectGraphRow(-1)
	case "select down", "next row":
		m.selectGraphRow(1)
	case "new session":
		if node, ok := m.mapNode(m.mp.selected); ok && node.Kind == "component" {
			return m.startSessionFormFromNode()
		}
	case "open card":
		m.mapOn = true
	case "refresh":
		return m.startGraph()
	}
	return m, nil
}

func (m Model) graphView(w, h int) []string {
	out := []string{m.titleLine(w)}
	if !m.mp.loaded {
		if m.mp.err != "" {
			for _, line := range wrap("! could not read the graph: "+m.mp.err, max(w-2, 8)) {
				out = append(out, "  "+sBad.Render(line))
			}
			return out
		}
		return append(out, sDim.Render("  reading the graph..."))
	}
	var footer []string
	if m.mp.removal != nil {
		// The removal question replaces the key line until the person answers.
		for _, line := range wrap(m.mp.removal.question, max(w-4, 1)) {
			footer = append(footer, clip("  "+line, w))
		}
		footer = append(footer, sDim.Render("  "+confirmHint))
	} else {
		if n := len(m.mp.dormant); n > 0 {
			label := fmt.Sprintf("%d dormant · d to show", n)
			if m.mp.showDormant {
				label = fmt.Sprintf("%d dormant · d to hide", n)
			}
			footer = append(footer, sDim.Render(clip("  "+label, w)))
		}
		footer = append(footer, sDim.Render(graphHintLine(w)))
	}
	body := max(h-1-len(footer), 1)
	if w >= graphWideWidth {
		listW := w * 2 / 5
		cardW := w - listW - 3
		list := m.graphListLines(listW, body)
		card := fitLines(m.mapFocusView(cardW, body), body)
		for i := 0; i < body; i++ {
			out = append(out, padLine(clip(list[i], listW), listW)+"   "+card[i])
		}
	} else {
		// The list takes at least 3 rows and at most half the body, and only
		// the rows there are. An empty list still takes one line for its message.
		listH := min(max(body/2, 3), body, max(len(m.graphRows()), 1))
		// One blank row sets the card apart from the list above it. Without
		// room for the blank row and a card, the list takes the whole body.
		if cardH := body - listH - 1; cardH > 0 {
			out = append(out, m.graphListLines(w, listH)...)
			out = append(out, "")
			out = append(out, fitLines(m.mapFocusView(w, cardH), cardH)...)
		} else {
			out = append(out, m.graphListLines(w, body)...)
		}
	}
	return append(out, footer...)
}

// graphListLines draws the rows that fit in h lines, centred on the selection.
// The list pads to h lines so the card beside it keeps its place.
func (m Model) graphListLines(w, h int) []string {
	rows := m.graphRows()
	out := make([]string, 0, h)
	if len(rows) == 0 {
		out = append(out, sDim.Render(clip("  no nodes to list", w)))
	}
	sel := m.graphRowIndex(rows)
	start := 0
	if len(rows) > h {
		start = min(max(sel-h/2, 0), len(rows)-h)
	}
	const kindW, stateW = 7, 10
	nameW := 0
	for _, r := range rows {
		nameW = max(nameW, 2+2*r.depth+ansi.StringWidth(graphBotLabel(r.node, m.graphName(r.key))))
	}
	nameW = min(nameW, max(w-kindW-stateW-2, 8))
	for i := start; i < len(rows) && len(out) < h; i++ {
		r := rows[i]
		marker := "  "
		if i == sel {
			marker = "› "
		}
		name := marker + strings.Repeat("  ", r.depth) + graphBotLabel(r.node, m.graphName(r.key))
		kind := graphKindLabel(r.node)
		state := m.graphRowState(r.key, r.node)
		line := cell(name, nameW) + " " + cell(kind, kindW) + " " + cell(state, stateW)
		if i == sel {
			out = append(out, graphSelectionStyle.Render(clip(line, w)))
			continue
		}
		out = append(out, clip(cell(name, nameW)+" "+cell(kind, kindW)+" "+graphStateStyle(state).Render(cell(state, stateW)), w))
	}
	for len(out) < h {
		out = append(out, "")
	}
	return out
}

// padLine pads a line that may carry colour to w columns. cell would strip
// its escape codes, so it is for plain text only.
func padLine(s string, w int) string {
	if pad := w - ansi.StringWidth(s); pad > 0 {
		return s + strings.Repeat(" ", pad)
	}
	return s
}

// fitLines pads or cuts lines to exactly n. The card returns fewer rows when
// nothing is selected, and the list beside it must keep its own rows.
func fitLines(lines []string, n int) []string {
	if len(lines) > n {
		return lines[:n]
	}
	for len(lines) < n {
		lines = append(lines, "")
	}
	return lines
}

// graphKindLabel names a row's kind the way the gateway does: repo, agent or
// cto. Nodes that carry no typed ref keep the older kind names.
func graphKindLabel(n protocol.Node) string {
	if n.Ref != nil {
		return n.Ref.Kind
	}
	switch n.Kind {
	case "component":
		return "repo"
	case "architect":
		return "agent"
	}
	return n.Kind
}

// graphRowState is the word a row shows: needs you, busy, idle, offline, or
// dormant for a node with no live session that is shown on request.
func (m Model) graphRowState(key string, n protocol.Node) string {
	if m.mp.dormant[key] {
		return "dormant"
	}
	return m.graphLiveRole(n)
}

func graphStateStyle(state string) lipgloss.Style {
	switch state {
	case "needs you":
		return sNeeds
	case "busy":
		return sBusy
	case "idle":
		return lipgloss.NewStyle()
	}
	return sDim
}

// graphHintLine drops whole hints, starting with the least important.
func graphHintLine(w int) string {
	direction := bindingPairHint(contextGraph, "select up", "select down")
	direction.label, direction.prio = "select", 0
	hs := []hint{{key: "enter", label: "card", prio: 0}, {key: "e", label: "charter", prio: 0}, direction, {key: "d", label: "dormant", prio: 1}, {key: "x/X", label: "remove", prio: 2}, {key: "n", label: "new session", prio: 2}, {key: "?", label: "help", prio: -1}}

	text := func() string {
		parts := make([]string, 0, len(hs))
		for _, h := range hs {
			parts = append(parts, h.key+" "+h.label)
		}
		if len(parts) == 0 {
			return ""
		}
		return "  " + strings.Join(parts, "  ")
	}
	for ansi.StringWidth(text()) > w && len(hs) > 0 {
		worst := 0
		for i, h := range hs {
			if h.prio >= hs[worst].prio {
				worst = i
			}
		}
		hs = append(hs[:worst:worst], hs[worst+1:]...)
	}
	return text()
}
