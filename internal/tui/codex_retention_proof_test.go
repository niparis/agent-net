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
