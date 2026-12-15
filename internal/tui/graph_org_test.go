package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/niparis/agent-net/internal/protocol"
)

// The agent card has the place block on top, taken from the graph's place
// data.
func TestAgentCardShowsPlace(t *testing.T) {
	agent := nodeRef("agent", "research")
	v := protocol.GraphView{Nodes: []protocol.Node{
		{Ref: agent, Name: "research", Kind: "agent", Charter: protocol.Charter{Purpose: "Research work", Accepts: "studies"}, Place: &protocol.NodePlace{
			Repo: "ingest-forge", RepoLead: "research", ReportsTo: "the CTO",
		}},
	}}
	m := openMap(t, mapModel(120, 40, v))
	m.mp.selected = graphRefKey(agent)
	text := ansi.Strip(m.testView())
	for _, want := range []string{
		"PLACE",
		"repo lead  ★ ingest-forge (research), reports to the CTO",
		"studies", "Research work",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("agent card missing %q:\n%s", want, text)
		}
	}
}
