package tui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/niparis/agent-net/internal/protocol"
)

// botModel is the repo ingest-forge, the agent strategist and the bot "Trade"
// (app "cursor", renamed), which may call the ingest-forge server. The bot node
// is selected.
func botModel(w, h int) Model {
	ref := func(kind, id string) *protocol.GraphRef { return &protocol.GraphRef{Kind: kind, ID: id} }
	bot := ref("agent", "app_494a4ad58773c780")
	v := protocol.GraphView{Nodes: []protocol.Node{
		{Name: "strategist", Ref: ref("agent", "strategist"), Charter: protocol.Charter{Purpose: "Strategy research"}},
		{Name: "ingest-forge", Ref: ref("repo", "ingest-forge")},
		{Name: "Trade", Ref: bot, Role: "bot", Charter: protocol.Charter{Purpose: "Places paper trades", Accepts: "trade ideas"},
			SessionCount: 1, Sessions: []protocol.GraphSession{{ID: "s_bot", Name: "Trade", Status: "idle"}},
			Bot: &protocol.NodeBot{Client: "Cursor", ConnectedAt: t0.Add(-48 * time.Hour).UnixNano(), CanCall: []string{"ingest-forge"}}},
	}}
	v.Edges = []protocol.Edge{{FromRef: bot, ToRef: ref("repo", "ingest-forge"), Kind: "calls"}}
	m := mapModel(w, h, v)
	m.snap.Agents = []protocol.AgentView{
		{SessionID: "lead", AgentID: "strategist", Profile: protocol.Profile{Name: "strategy lead"}, Hostname: "desk", Online: true, Status: "idle"},
		{SessionID: "s_bot", AgentID: bot.ID, Harness: "bot", Profile: protocol.Profile{Name: "Trade"}, Online: true, Status: "idle"},
		{SessionID: "ingest", Repo: protocol.RepoInfo{Project: "ingest-forge"}, Online: true, Status: "idle"},
	}
	m.applyMap(mapMsg{view: v, at: t0})
	m.tab = graphTab
	m.mp.selected = graphRefKey(bot)
	return m
}

func TestGraphBotNodeShowsMarkerCardAndCallsEdge(t *testing.T) {
	m := botModel(130, 38)
	list := ansi.Strip(strings.Join(m.graphListLines(60, 10), "\n"))
	if !strings.Contains(list, "⚙ Trade") || strings.Contains(list, "⚙ strategist") {
		t.Errorf("only the bot carries the bot marker:\n%s", list)
	}
	card := ansi.Strip(keys(m, "enter").testView())
	if !strings.Contains(card, "calls") {
		t.Errorf("the calls edge is not on the card:\n%s", card)
	}
	for _, want := range []string{
		"Trade", "CLIENT  Cursor", "CONNECTED  ", "LAST USED  never", "can call: ingest-forge",
		"A bot reads its charter only if",
	} {
		if !strings.Contains(card, want) {
			t.Errorf("card missing %q:\n%s", want, card)
		}
	}
}

func TestGraphBotCannotBePickedAsLead(t *testing.T) {
	m := botModel(130, 38)
	m = m.startLeadPicker(protocol.GraphRef{Kind: "repo", ID: "ingest-forge"}, "ingest-forge")
	for _, c := range m.leadPicker.choices {
		if strings.Contains(c.name, "Trade") {
			t.Fatalf("the bot is offered as a lead: %q", c.name)
		}
	}
}

func TestGraphBotGoldens(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		m := keys(botModel(size[0], size[1]), "enter")
		golden(t, fmt.Sprintf("graph_bot_card_%dx%d", size[0], size[1]), m.testView())
	}
}
