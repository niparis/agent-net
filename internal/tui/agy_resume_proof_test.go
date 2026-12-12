package tui

import (
	"errors"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/niparis/agent-net/internal/protocol"
)

// The owner pressed Enter on the uadd3 lead, which the gateway showed offline
// while its agy still ran. The daemon now starts no second agy: the resume
// answers the running process, and the TUI enters that same session. A resume
// of a subagent conversation is refused with a line that says why.
// The frames go to AGENT_NET_PROOF_DIR when it is set.
func TestVisualProofResumeRunningAgyLead(t *testing.T) {
	const id = "s_0000000000000001"
	for _, size := range []struct{ w, h int }{{80, 24}, {120, 34}} {
		m, src := workerModel(size.w, size.h)
		m = quietFixtures(m)
		a := &m.snap.Agents[0]
		a.Online, a.Harness, a.Model, a.Profile.Name, a.Cwd = false, "agy", "", "uadd3 - lead", "/Users/example/code/uadd3"
		a.LastSeen = t0.Add(-3 * time.Hour).Unix()
		m.showOffline = true
		m = selectID(m, id)
		plan := &protocol.EnterPlan{Argv: []string{"herdr", "terminal", "attach", "term_a", "--takeover"}, Note: "Press ctrl+] to come back here; uadd3 - lead keeps running."}
		src.sessionStart = protocol.StartedSession{ID: "start_1", Status: "started", Attached: true, SessionID: id, Harness: "agy", EnterPlan: plan}
		src.enterPlan = *plan

		m, _ = press(m, tea.KeyPressMsg{Code: tea.KeyEnter})
		frame := ansi.Strip(m.testView())
		writeProofFrame(t, "agy-resume", size.w, size.h, "1-ask", "press Enter on the offline uadd3 lead", "the TUI asks to resume it", frame)

		m, cmd := press(m, tea.KeyPressMsg{Code: tea.KeyEnter})
		m, cmd = press2(m, cmd())
		if cmd == nil {
			t.Fatalf("%dx%d: the resume of the running lead enters nothing: %s", size.w, size.h, m.testView())
		}
		m, _ = press2(m, cmd())
		if len(src.sessionResumes) != 1 || len(src.enters) != 1 || src.enters[0].SessionID != id {
			t.Fatalf("%dx%d: want one resume and an enter of the same lead: resumes %+v enters %+v", size.w, size.h, src.sessionResumes, src.enters)
		}
		frame = ansi.Strip(m.testView())
		writeProofFrame(t, "agy-resume", size.w, size.h, "2-enter-running", "answer yes with Enter", "the TUI enters the lead session that runs; no new session", frame)
	}
	for _, size := range []struct{ w, h int }{{80, 24}, {120, 34}} {
		m, src := workerModel(size.w, size.h)
		m = quietFixtures(m)
		a := &m.snap.Agents[0]
		a.Online, a.Harness, a.Model, a.Profile.Name, a.Cwd = false, "agy", "", "uadd3", "/Users/example/code/uadd3"
		a.LastSeen = t0.Add(-30 * time.Minute).Unix()
		m.showOffline = true
		m = selectID(m, id)
		src.sessionErr = errors.New("a subagent is not resumed alone: it runs in its parent's agy (parent conversation 436c900f-e449-49de-898f-1a65a40cd737)")

		m, cmd := press(m, tea.KeyPressMsg{Code: tea.KeyEnter})
		m, next := press2(m, cmd())
		frame := ansi.Strip(m.testView())
		last := lines(frame)[len(lines(frame))-1]
		if !strings.Contains(last, "a subagent is not resumed alone: it runs in its parent's agy") || next != nil || len(src.enters) != 0 {
			t.Fatalf("%dx%d: the refusal does not say why, or something opened: %q enters %+v", size.w, size.h, last, src.enters)
		}
		writeProofFrame(t, "agy-resume", size.w, size.h, "3-subagent", "press Enter on an offline subagent session", "the line says a subagent is not resumed alone, and why", frame)
	}
}
