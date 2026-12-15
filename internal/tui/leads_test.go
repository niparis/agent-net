package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/charmbracelet/x/ansi"
	"github.com/niparis/agent-net/internal/protocol"
)

func TestOwnerDefaultLeadHasNoMarkOrWidthCost(t *testing.T) {
	m := quietFixtures(newModel(120, 34))
	for i := range m.snap.Agents {
		m.snap.Agents[i].RepoLead = true
		m.snap.Agents[i].RepoLeadExplicit = false
	}
	got := m.testView()
	if strings.Contains(got, "★") {
		t.Fatalf("owner-default leads should not be marked:\n%s", got)
	}
	golden(t, "leads_owner_default_120x34", got)
}

type leadTestSource struct {
	*fakeSource
	lead protocol.LeadSetRequest
}

func (s *leadTestSource) Call(_ context.Context, method string, arg any) (json.RawMessage, error) {
	if method == protocol.OpLeadSet {
		s.lead = arg.(protocol.LeadSetRequest)
	}
	return json.RawMessage(`{}`), nil
}

func TestLeadLimitGoldens(t *testing.T) {
	for _, size := range []struct{ w, h int }{{80, 24}, {120, 34}, {160, 40}} {
		m, base := workerModel(size.w, size.h)
		m = quietFixtures(m)
		m.src = &settingsValuesTestSource{fakeSource: base}
		for i := range m.snap.Agents {
			if m.snap.Agents[i].SessionID == "s_0000000000000002" {
				m.snap.Agents[i].RepoLead = true
				m.snap.Agents[i].RepoLeadExplicit = true
				m.snap.Agents[i].RepoAgentCount = 3
			}
			if m.snap.Agents[i].SessionID == "s_0000000000000001" {
				m.snap.Agents[i].RepoAgentCount = 4
			}
		}
		golden(t, fmt.Sprintf("leads_sessions_%dx%d", size.w, size.h), m.testView())
	}
}

// leadGraphFixture is a typed read with three Repos and one Agent.
func leadGraphFixture() protocol.GraphView {
	return protocol.GraphView{
		Nodes: []protocol.Node{
			{Ref: nodeRef("repo", "cogforge"), Name: "cogforge", Kind: "component"},
			{Ref: nodeRef("repo", "shop"), Name: "shop", Kind: "component"},
			{Ref: nodeRef("repo", "homelab"), Name: "homelab", Kind: "component"},
			{Ref: nodeRef("agent", "api-architect"), Name: "api-architect", Kind: "architect"},
		},
		Edges: []protocol.Edge{
			{From: "api-architect", To: "cogforge", Kind: "deploys", FromRef: nodeRef("agent", "api-architect"), ToRef: nodeRef("repo", "cogforge")},
			{From: "cogforge", To: "shop", Kind: "depends", FromRef: nodeRef("repo", "cogforge"), ToRef: nodeRef("repo", "shop")},
		},
	}
}

func TestLeadPickerAndRepoCardGoldens(t *testing.T) {
	for _, size := range []struct{ w, h int }{{80, 24}, {120, 34}, {160, 40}} {
		v := leadGraphFixture()
		v.Nodes[0].AgentCount = 4
		v.Nodes[0].Owner = nodeRef("agent", "api-architect")
		m := mapModel(size.w, size.h, v)
		m.applyMap(mapMsg{view: v, at: t0})
		m.tab = graphTab
		m.mp.selected = "cogforge"
		m.mapOn = true
		golden(t, fmt.Sprintf("leads_repo_%dx%d", size.w, size.h), m.testView())
		m = m.startLeadPicker(protocol.GraphRef{Kind: "repo", ID: "cogforge"}, "cogforge")
		golden(t, fmt.Sprintf("leads_picker_%dx%d", size.w, size.h), m.testView())
	}
}

func TestSessionLeadPickerAndMark(t *testing.T) {
	m, base := workerModel(120, 34)
	src := &leadTestSource{fakeSource: base}
	m.src = src
	repo := protocol.GraphRef{Kind: "repo", ID: "demo"}
	m.mp.full = protocol.GraphView{Nodes: []protocol.Node{{Name: "demo", Ref: &repo}}}
	m.snap.Agents = []protocol.AgentView{{AgentID: "agent", AgentName: "Agent", SessionID: "session1", RepoContext: "demo", Online: true, RepoLead: true, RepoLeadExplicit: true}, {AgentID: "agent", AgentName: "Agent", SessionID: "session2", RepoContext: "demo", Online: true}}
	m = m.startLeadPicker(repo, "demo")
	found := false
	for i, c := range m.leadPicker.choices {
		if c.ref != nil && c.ref.Kind == "session" && c.ref.ID == "session1" {
			m.leadPicker.index = i
			found = true
		}
	}
	if !found {
		t.Fatal("session missing from picker")
	}
	_, cmd := press(m, tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("missing save")
	}
	cmd()
	if src.lead.Lead == nil || *src.lead.Lead != (protocol.GraphRef{Kind: "session", ID: "session1"}) {
		t.Fatalf("lead: %+v", src.lead)
	}
	for i, a := range m.snap.Agents {
		marked := strings.Contains(ansi.Strip(m.nameText(a, treeMark{}, 30)), "★")
		if marked != (i == 0) {
			t.Fatalf("session %d marked=%v", i, marked)
		}
	}
}
