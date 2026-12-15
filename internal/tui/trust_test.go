package tui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestTrustNeedsASelectedSession(t *testing.T) {
	empty := &fakeSource{snap: Snapshot{Connected: true}}
	m := New(empty)
	m = send(m, tea.WindowSizeMsg{Width: 100, Height: 24})
	m, _ = openSessionSetting(m, 0)
	if !m.notice.err {
		t.Fatal("missing selection should fail")
	}
}

func TestTrustKeyIsInHelp(t *testing.T) {
	m, _ := workerModel(160, 40)
	foot := lines(m.testView())
	if hints := strings.Split(ansi.Strip(foot[len(foot)-1]), "  "); len(hints) > 8 {
		t.Errorf("footer has too many hints: %q", foot[len(foot)-1])
	}
	m, _ = press(m, tea.KeyPressMsg{Text: "?", Code: []rune("?")[0]})
	if !strings.Contains(strings.Join(m.helpContent(160), "\n"), "toggle peer trust") {
		t.Error("help lacks the settings menu rule")
	}
	_ = protocol.OpSessionTrust
}

func TestSessionTrustUsesSelectedSession(t *testing.T) {
	src := &fakeSource{snap: fakeSnapshot()}
	m := New(src)
	m.snap = src.snap
	m.selected = "s_0000000000000001"
	a, ok := m.selectedAgent()
	if !ok {
		t.Fatal("missing selected session")
	}
	m, cmd := m.startTrust()
	if cmd != nil {
		cmd()
	}
	if m.mode == modeTrust {
		_, cmd = m.trustKey(tea.KeyPressMsg{Text: "y", Code: 'y'})
		if cmd != nil {
			cmd()
		}
	}
	if len(src.trusts) != 1 || src.trusts[0].id != a.SessionID || src.trusts[0].on == a.PeerTrust {
		t.Fatalf("trust calls: %+v", src.trusts)
	}
}
