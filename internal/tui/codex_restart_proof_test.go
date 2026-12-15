package tui

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestCodexRestartProofScenario(t *testing.T) {
	for _, size := range []struct{ w, h int }{{80, 24}, {120, 34}} {
		for _, step := range []struct {
			name, action string
			online       bool
		}{
			{"offline", "open Sessions for the stopped Codex thread", false},
			{"resumed", "open Sessions after resuming the same Codex thread", true},
			{"restarted", "open Sessions after restarting the live Codex thread", true},
		} {
			snap := fakeSnapshot()
			id := "s_0000000000000001"
			for i := range snap.Agents {
				if snap.Agents[i].SessionID == id {
					a := &snap.Agents[i]
					a.Harness = "codex"
					a.Model = "gpt-test"
					a.Profile.Name = "codex-probe"
					a.Online = step.online
					a.Status = "idle"
				}
			}
			src := &fakeSource{snap: snap, events: fakeEvents(), usage: fakeUsage(), counts: fakeCounts(), tops: fakeTops()}
			m := New(src)
			m.activeOnly = false
			m.filter = "codex-probe"
			m.loc, m.now = time.UTC, func() time.Time { return t0 }
			m = send(m, tea.WindowSizeMsg{Width: size.w, Height: size.h})
			m = selectID(quietFixtures(refresh(m, src)), id)
			frame := ansi.Strip(m.testView())
			row := sessionRowLine(frame, "codex-probe")
			if row == "" {
				t.Fatalf("%s %dx%d: thread row missing:\n%s", step.name, size.w, size.h, frame)
			}
			expected := "the thread row reads idle"
			if !step.online {
				expected = "the thread row reads offline"
			}
			want := "idle"
			if !step.online {
				want = "offline"
			}
			if !strings.Contains(row, want) {
				t.Fatalf("%s %dx%d: want %s in row %q", step.name, size.w, size.h, want, row)
			}
			writeProofFrame(t, "codex-restart", size.w, size.h, step.name, step.action, expected, frame)
		}
	}
}
