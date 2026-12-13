package tui

import (
	tea "charm.land/bubbletea/v2"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func nodeRef(kind, id string) *protocol.GraphRef {
	return &protocol.GraphRef{Kind: kind, ID: id}
}

func graphHomeFixture(lead bool) protocol.GraphView {
	repo := nodeRef("repo", "workbench")
	agent := nodeRef("agent", "builder")
	home := protocol.Node{Name: "workbench", Ref: repo, Sessions: []protocol.GraphSession{{ID: "home-live", Status: "idle"}}}
	if lead {
		home.Lead = agent
	} else {
		home.Owner = agent
	}
	return protocol.GraphView{Nodes: []protocol.Node{
		home,
		{Name: "workbench", Ref: agent, Sessions: []protocol.GraphSession{{ID: "agent-live", Status: "idle"}}},
		{Name: "second", Ref: nodeRef("repo", "second"), Owner: agent, Sessions: []protocol.GraphSession{{ID: "second-live", Status: "idle"}}},
	}}
}

func TestGraphSameNameHomeMergesSharedOwnerOrLead(t *testing.T) {
	for _, lead := range []bool{false, true} {
		t.Run(map[bool]string{false: "owner", true: "lead"}[lead], func(t *testing.T) {
			v := graphHomeFixture(lead)
			m := mapModel(120, 34, v)
			m.applyMap(mapMsg{view: v, at: t0})
			if got := m.mp.aliases["agent\x00builder"]; got != "workbench" {
				t.Fatalf("shared agent's home alias = %q", got)
			}
			if _, ok := m.mp.merged["workbench"]; !ok {
				t.Fatal("home repo and same-name agent were not merged")
			}
			if _, ok := m.mp.merged["second"]; ok {
				t.Fatal("agent also merged into its other repo")
			}
			count := 0
			for _, r := range m.graphRows() {
				if r.key == "workbench" {
					count++
				}
				if r.key == "agent\x00builder" {
					t.Fatal("merged agent still appears")
				}
			}
			if count != 1 {
				t.Fatalf("home label appears %d times", count)
			}
		})
	}
}

func TestGraphSharedHomeCleanupArchivesReposBeforeAgent(t *testing.T) {
	v := graphHomeFixture(false)
	for i := range v.Nodes {
		v.Nodes[i].Sessions = nil
	}
	m := mapModel(120, 34, v)
	m.snap.Agents = nil
	src := &archiveGraphSource{fakeSource: m.src.(*fakeSource)}
	m.src = src
	m.applyMap(mapMsg{view: v, at: t0})
	m, _ = m.startGraphRemoval(true)
	_, cmd := m.graphRemovalKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	cmd()
	if len(src.calls) != 3 {
		t.Fatalf("cleanup calls: %+v", src.calls)
	}
	agentSeen := false
	for _, call := range src.calls {
		if call.Kind == "agent" {
			agentSeen = true
		}
		if call.Kind == "repo" && agentSeen {
			t.Fatal("shared agent tombstoned before all of its repos were archived")
		}
	}
}
