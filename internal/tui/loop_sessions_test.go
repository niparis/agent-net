package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/niparis/agent-net/internal/protocol"
)

func sampleLoop() *protocol.LoopView {
	return &protocol.LoopView{Every: "4h", LastTick: t0.Add(-5 * time.Minute).Unix(), NextTick: t0.Add(3*time.Hour + 55*time.Minute).Unix(),
		TicksToday: 3, ProgressToday: 2, LastResult: "parser: wrote the lexer tests, parser next"}
}

func TestSessionsMarkOnlyLoopTarget(t *testing.T) {
	for _, scenario := range []struct {
		name string
		size [2]int
	}{{"open at 120x34", [2]int{120, 34}}, {"resize to 80x24", [2]int{80, 24}}} {
		t.Run(scenario.name, func(t *testing.T) {
			size := scenario.size
			m := quietFixtures(newModel(size[0], size[1]))
			agents := append([]protocol.AgentView(nil), m.snap.Agents...)
			lead := agents[0]
			lead.AgentID, lead.AgentName, lead.RepoLead, lead.RepoLeadExplicit = "agent-lead", "lead", true, true
			lead.Repo.Project = "tenebrae"
			lead.Loop = sampleLoop()
			lead.LoopTarget = true
			member := agent("s_0000000000000101", "n_mac", "Mac", "claude", "tenebrae-member", nil)
			member.AgentID, member.AgentName = "agent-member", "member"
			member.Repo.Project = "tenebrae"
			member.Loop = sampleLoop()
			worker := agent("s_0000000000000102", "n_mac", "Mac", "claude", "tenebrae-worker", nil)
			worker.Repo.Project = "tenebrae"
			worker.Worker = &protocol.WorkerInfo{Title: "worker task"}
			worker.Loop = sampleLoop()
			agents = append([]protocol.AgentView{lead, member, worker}, agents[1:]...)
			m.snap.Agents = agents
			view := m.testView()
			golden(t, "loop_sessions_"+itoa(size[0])+"x"+itoa(size[1]), view)
			plain := ansi.Strip(view)
			if got := strings.Count(plain, "↻"); got != 1 {
				t.Errorf("%dx%d: %d loop marks, want 1:\n%s", size[0], size[1], got, plain)
			}
			for _, l := range strings.Split(plain, "\n") {
				if strings.Contains(l, "↻") && !strings.Contains(l, "tenebrae-") {
					t.Errorf("the mark is on the wrong row: %q", l)
				}
			}
		})
	}
}

func TestSessionsMarkOnlyTheAgentLoopTarget(t *testing.T) {
	m := quietFixtures(newModel(120, 34))
	lead := agent("s_0000000000000111", "n_mac", "Mac", "claude", "agent-lead", nil)
	lead.AgentID, lead.AgentName, lead.AgentLeadSession = "agent-a", "agent-a", lead.SessionID
	lead.Loop, lead.LoopTarget = sampleLoop(), true
	other := agent("s_0000000000000112", "n_mac", "Mac", "claude", "agent-other", nil)
	other.AgentID, other.AgentName, other.AgentLeadSession = "agent-a", "agent-a", lead.SessionID
	other.Loop = sampleLoop()
	m.snap.Agents = []protocol.AgentView{lead, other}
	view := ansi.Strip(m.testView())
	if got := strings.Count(view, "↻"); got != 1 || !strings.Contains(view, "agent-lead ↻") || strings.Contains(view, "agent-other ↻") {
		t.Fatalf("agent loop mark count = %d:\n%s", got, view)
	}
}

func TestLoopSessionProofScenario(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		m := quietFixtures(newModel(size[0], size[1]))
		lead := agent("s_0000000000000111", "n_mac", "Mac", "codex", "project-lead", nil)
		lead.AgentID, lead.AgentName, lead.RepoLead = "project-lead", "project-lead", true
		lead.Repo.Project = "project"
		lead.Loop, lead.LoopTarget = sampleLoop(), true
		member := agent("s_0000000000000112", "n_mac", "Mac", "codex", "project-member", nil)
		member.AgentID, member.AgentName = "project-member", "project-member"
		member.Repo.Project = "project"
		m.snap.Agents = []protocol.AgentView{lead, member}
		frame := ansi.Strip(m.testView())
		if !strings.Contains(frame, "project-lead ↻") || !strings.Contains(frame, "project-member") || strings.Contains(frame, "project-member ↻") {
			t.Fatalf("%dx%d: unexpected session list:\n%s", size[0], size[1], frame)
		}
		writeProofFrame(t, "loop-session", size[0], size[1], "open", "open the session list", "the lead has a loop mark and the member does not", frame)
	}
}
