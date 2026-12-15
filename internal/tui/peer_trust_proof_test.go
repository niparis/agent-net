package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestPeerTrustProofScenario(t *testing.T) {
	for _, step := range []string{"open", "confirm", "enabled"} {
		m := newModel(120, 34)
		m = selectID(m, "s_0000000000000001")
		m = keys(m, "d")
		action := "open the selected session details"
		want := "trust"
		if step == "confirm" {
			m, _ = m.startTrust()
			action = "select peer trust and press space"
			want = "act on peer requests"
		}
		if step == "enabled" {
			for i := range m.snap.Agents {
				if m.snap.Agents[i].SessionID == m.selected {
					m.snap.Agents[i].PeerTrust = true
				}
			}
			m, _ = press(m, tea.KeyPressMsg{Code: tea.KeyRight})
			action = "open details after peer trust is enabled"
			want = "trust"
		}
		frame := ansi.Strip(m.testView())
		if !strings.Contains(frame, want) {
			t.Fatalf("%s: missing %q\n%s", step, want, frame)
		}
		writeProofFrame(t, "peer-trust", 120, 34, step, action, want, frame)
	}
}

func TestGraphPeerRulesProofScenario(t *testing.T) {
	m := openMap(t, mapModel(120, 34, richGraph()))
	m.mp.selected = "tenebrae"
	frame := ansi.Strip(m.testView())
	if !strings.Contains(frame, "depends") || strings.Contains(frame, "depends ask") {
		t.Fatalf("graph did not show plain edges:\n%s", frame)
	}
	writeProofFrame(t, "peer-trust", 120, 34, "graph", "open the graph card for the project", "edges show their kind without request rules", frame)
}
