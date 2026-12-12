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

func TestLeadAndRepoLimitDisplay(t *testing.T) {
	m := Model{}
	a := protocol.AgentView{RepoLead: true, RepoLeadExplicit: true, Online: true, RepoMaxAgents: 3, RepoAgentCount: 4, RepoOverMax: true}
	if got := ansi.Strip(m.nameText(a, treeMark{}, 30)); !strings.Contains(got, "★ ") {
		t.Fatalf("lead mark missing: %q", got)
	}

	a.Repo.Project = "zeta"
	b := protocol.AgentView{RepoMaxAgents: 3, RepoAgentCount: 3}
	b.Repo.Project = "alpha"
	m.snap.Agents = []protocol.AgentView{b, a, a}
	if got := ansi.Strip(m.repoLimitsLine(80)); got != "agents per repo: zeta 4/3 over max · alpha 3/3" {
		t.Fatalf("limit line: %q", got)
	}
	if got := ansi.Strip(m.groupLine(group{host: "host", agents: []protocol.AgentView{a}}, 80)); strings.Contains(got, "4/3") {
		t.Fatalf("limit on machine: %q", got)
	}
	if got := ansi.Strip(m.repoLimitsLine(32)); !strings.HasSuffix(got, "…") || !strings.Contains(got, "zeta 4/3") {
		t.Fatalf("truncated limits: %q", got)
	}
}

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

func TestStartMaxPromptKeys(t *testing.T) {
	m, base := workerModel(120, 34)
	src := &settingsValuesTestSource{fakeSource: base}
	m.src = src
	base.sessionStart = protocol.StartedSession{Status: "started"}
	change := &protocol.SettingsChange{Key: "max_agents", Level: "repo", Scope: "garden", Value: []byte("4"), Expect: []byte("3")}
	m, _ = m.onSessionStarted(sessionStartedMsg{req: protocol.SessionStartRequest{Project: "garden"}, res: protocol.StartedSession{Status: "failed", Error: "garden already has 3 agents (max 3). Stop one, or raise the max to 4.", SuggestedChange: change}})
	if m.sessionPending == nil || !strings.Contains(m.testView(), "y raise the max to 4 and start · esc cancel") {
		t.Fatal("missing max prompt")
	}
	cancelled, cmd := press(m, tea.KeyPressMsg{Code: tea.KeyEscape})
	if cancelled.sessionPending != nil || cmd != nil {
		t.Fatal("escape did not cancel")
	}
	_, cmd = press(m, tea.KeyPressMsg{Code: 'y', Text: "y"})
	if cmd == nil {
		t.Fatal("y did not raise max")
	}
	cmd()
	if len(src.write.Changes) != 1 || src.write.Changes[0].Scope != "garden" || len(base.sessionStarts) != 1 {
		t.Fatalf("write %+v starts %+v", src.write, base.sessionStarts)
	}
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
				m.snap.Agents[i].RepoMaxAgents = 3
				m.snap.Agents[i].RepoAgentCount = 3
			}
			if m.snap.Agents[i].SessionID == "s_0000000000000001" {
				m.snap.Agents[i].RepoMaxAgents = 3
				m.snap.Agents[i].RepoAgentCount = 4
				m.snap.Agents[i].RepoOverMax = true
			}
		}
		golden(t, fmt.Sprintf("leads_sessions_%dx%d", size.w, size.h), m.testView())
		change := &protocol.SettingsChange{Key: "max_agents", Level: "repo", Scope: "garden", Value: []byte("4"), Expect: []byte("3")}
		m, _ = m.onSessionStarted(sessionStartedMsg{req: protocol.SessionStartRequest{Project: "garden"}, res: protocol.StartedSession{Status: "failed", Error: "garden already has 3 agents (max 3). Stop one, or raise the max to 4.", SuggestedChange: change}})
		golden(t, fmt.Sprintf("leads_refused_%dx%d", size.w, size.h), m.testView())
	}
}

func TestLeadLiveSession(t *testing.T) {
	m := Model{snap: Snapshot{Agents: []protocol.AgentView{{AgentID: "a", Online: true}}}}
	if !m.leadLive(protocol.AgentView{AgentID: "a", RepoLead: true}) {
		t.Fatal("another live session should keep the lead bright")
	}
	if m.leadLive(protocol.AgentView{AgentID: "b", RepoLead: true}) {
		t.Fatal("lead without a live session should be dim")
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
		v.Nodes[0].MaxAgents = 3
		v.Nodes[0].AgentCount = 4
		v.Nodes[0].OverMax = true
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

func TestRepoLimitCardLabel(t *testing.T) {
	if got := repoLimitCardText(4, 3); got != "agents 4/3 · over max" {
		t.Fatal(got)
	}
	if got := repoLimitCardText(3, 3); got != "agents 3/3" {
		t.Fatal(got)
	}
}

func TestRepoLimitsTruncateAt80Golden(t *testing.T) {
	m, _ := workerModel(80, 24)
	m = quietFixtures(m)
	for i := range m.snap.Agents {
		if i < 4 {
			m.snap.Agents[i].RepoMaxAgents = 3
			m.snap.Agents[i].RepoAgentCount = 3
			m.snap.Agents[i].Repo.Project = fmt.Sprintf("project-with-long-name-%d", i)
		}
	}
	m.snap.Agents[3].RepoAgentCount = 4
	golden(t, "leads_limits_truncated_80x24", m.testView())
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
