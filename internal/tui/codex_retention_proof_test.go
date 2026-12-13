package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/niparis/agent-net/internal/protocol"
)

// The daemon's real-CLI scenario proves this state survives a restart and the
// server's idle delay. Here the existing renderer captures its visible row.
func TestCodexRetentionProofScenario(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		for _, step := range []struct{ name, action string }{
			{"open", "open Sessions after the background thread's first turn"},
			{"restart", "open Sessions after the daemon restarts"},
			{"idle", "open Sessions after the unsubscribed control thread unloads"},
		} {
			m := newModel(size[0], size[1])
			a := m.snap.Agents[0]
			a.SessionID = "s_retention"
			a.Repo.Project = "retention"
			m.snap.Nodes = m.snap.Nodes[:1]
			m.usage.counts = &protocol.SessionCounts{Online: 1}
			a.Profile.Name, a.Title = "assets", "retention probe"
			a.Harness, a.Mode, a.Status, a.Online = "codex", protocol.ModeUnknown, "idle", true
			a.Cwd, a.Model = "/work/retention", "mock-model"
			a.LastActive, a.LastSeen = t0.Unix(), t0.Unix()
			m.snap.Agents = []protocol.AgentView{a}
			m.selected = a.SessionID
			frame := ansi.Strip(m.testView())
			if row := sessionRowLine(frame, "assets"); !strings.Contains(row, "idle") {
				t.Fatalf("%dx%d %s: missing online idle Codex row: %q\n%s", size[0], size[1], step.name, row, frame)
			}
			writeProofFrame(t, "codex-retention", size[0], size[1], step.name, step.action,
				"the assets Codex session is visible and idle", frame)
		}
	}
}

func codexQuitProofModel(w, h int, online bool) Model {
	m := newModel(w, h)
	a := m.snap.Agents[0]
	a.SessionID, a.Profile.Name, a.Title = "s_quit", "assets", "quit probe"
	a.Harness, a.Mode, a.Status, a.Online = "codex", protocol.ModeUnknown, "idle", online
	a.Cwd, a.Model = "/work/quit", "mock-model"
	a.Repo.Project = "quit"
	a.LastActive, a.LastSeen = t0.Unix(), t0.Unix()
	m.snap.Agents = []protocol.AgentView{a}
	m.snap.Nodes = m.snap.Nodes[:1]
	m.usage.counts = &protocol.SessionCounts{}
	if online {
		m.usage.counts.Online = 1
	}
	m.selected = a.SessionID
	return m
}

// Protocol lifecycle coverage lives in TestCodexShutdownThreadGoesOffline.
// These independent frames show how that offline state appears to the owner.
func TestCodexQuitProofScenario(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		for _, step := range []struct {
			name, action  string
			online, ended bool
		}{
			{"open", "open Sessions with the Codex thread idle", true, false},
			{"quit", "type /quit in Codex; open Sessions after the offline snapshot arrives", false, false},
			{"ended", "open Sessions after /quit; press v to include ended sessions", false, true},
		} {
			m := codexQuitProofModel(size[0], size[1], step.online)
			if step.ended {
				m, _ = press(m, keyRune("v"))
			}
			frame := ansi.Strip(m.testView())
			row := sessionRowLine(frame, "assets")
			if step.online && !strings.Contains(row, "idle") {
				t.Fatalf("missing online row:\n%s", frame)
			}
			if !step.online && !step.ended && row != "" {
				t.Fatalf("ended thread still visible:\n%s", frame)
			}
			if step.ended && row == "" {
				t.Fatalf("ended conversation missing:\n%s", frame)
			}
			writeProofFrame(t, "codex-quit", size[0], size[1], step.name, step.action, "only online threads appear until ended sessions are requested", frame)
		}
	}
}
