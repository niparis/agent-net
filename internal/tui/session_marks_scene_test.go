package tui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/niparis/agent-net/internal/protocol"
)

// sessionMarksFixture shows one lasting lead, one lasting member, one lasting
// member in the background and one worker under the member. The three markers
// must tell them apart at a glance.
func sessionMarksFixture() Snapshot {
	const (
		leadID   = "s_00000000000000b1"
		memberID = "s_00000000000000b2"
		bgID     = "s_00000000000000b3"
		workerID = "s_00000000000000b4"
	)
	repo := protocol.RepoInfo{Root: "/Users/n/code/uadd3", Worktree: "/Users/n/code/uadd3", Project: "uadd3",
		Remote: "git@git.example.com:team/uadd3.git", Branch: "main"}
	return Snapshot{Connected: true, NodeID: "n_mac", Version: "v0.4.0", Agents: []protocol.AgentView{
		agent(leadID, "n_mac", "Mac", "claude", "lead", func(a *protocol.AgentView) {
			a.Mode, a.Status, a.Model = protocol.ModeForeground, "busy", "claude-opus-5-5"
			a.AgentID, a.AgentName, a.RepoLead, a.RepoLeadExplicit = "a_uadd3", "uadd3", true, true
			a.Cwd, a.Repo = "/Users/n/code/uadd3", repo
			a.Profile.Task = "steer the campaign"
			a.LastActive = t0.Add(-time.Minute).Unix()
		}),
		agent(memberID, "n_mac", "Mac", "claude", "member", func(a *protocol.AgentView) {
			a.Mode, a.Status, a.Model = protocol.ModeForeground, "idle", "claude-opus-5-5"
			a.AgentID, a.AgentName = "a_uadd3", "uadd3"
			a.Parent = leadID
			a.Cwd, a.Repo = "/Users/n/code/uadd3.worktrees/campaign/main", repo
			a.Profile.Task = "own the campaign crate"
			a.LastActive = t0.Add(-2 * time.Minute).Unix()
		}),
		agent(bgID, "n_mac", "Mac", "claude", "bg", func(a *protocol.AgentView) {
			a.Mode, a.Status, a.Model = protocol.ModeBackground, "idle", "claude-opus-5-5"
			a.AgentID, a.AgentName = "a_uadd3", "uadd3"
			a.Parent = leadID
			a.Cwd, a.Repo = "/Users/n/code/uadd3", repo
			a.Profile.Task = "read the map"
			a.LastActive = t0.Add(-3 * time.Minute).Unix()
		}),
		agent(workerID, "n_mac", "Mac", "opencode", "run 1", func(a *protocol.AgentView) {
			a.Mode, a.Status, a.Model = protocol.ModeBackground, "idle", "anthropic/claude-haiku-4-5"
			a.Parent = memberID
			a.Cwd, a.Repo = "/Users/n/code/uadd3.worktrees/campaign/w1", repo
			a.Worker = &protocol.WorkerInfo{ID: "w_b4", Owner: memberID, Project: "uadd3",
				StartedAt: t0.Add(-3 * time.Minute).Unix(), Task: "scaffold the campaign crate"}
			a.Profile.Task = "scaffold the campaign crate"
			a.LastActive = t0.Add(-4 * time.Minute).Unix()
		}),
	}}
}

func sessionMarksModel(w, h int) Model {
	src := &fakeSource{snap: sessionMarksFixture(), events: fakeEvents()}
	m := New(src)
	m.loc, m.now = time.UTC, func() time.Time { return t0 }
	m = send(m, tea.WindowSizeMsg{Width: w, Height: h})
	return quietFixtures(settle(refresh(m, src)))
}

// TestSessionMarksScene writes the Sessions screen at both owner sizes. The
// lead has its star, the plain member none, the background member "◐" and the
// worker the same "⚙" it has on every harness.
func TestSessionMarksScene(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		m := sessionMarksModel(size[0], size[1])
		view := m.testView()
		plain := ansi.Strip(view)
		for _, tc := range []struct {
			row     string
			mark    string
			notMark string
		}{
			{"lead", "★", "◐"},
			{"member", "", "◐"},
			{"bg", "◐", ""},
			{"run 1", "⚙", "◐"},
		} {
			row := sessionRow(t, plain, tc.row)
			if tc.mark != "" && !strings.Contains(row, tc.mark) {
				t.Errorf("%d columns: %q lacks %q in %q", size[0], tc.row, tc.mark, row)
			}
			if tc.notMark != "" && strings.Contains(row, tc.notMark) {
				t.Errorf("%d columns: %q has %q in %q", size[0], tc.row, tc.notMark, row)
			}
		}
		golden(t, fmt.Sprintf("session_marks_%dx%d", size[0], size[1]), view)
	}
}
