package tui

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/niparis/agent-net/internal/protocol"
)

// ctoUIModel is the screen a CTO request changes, with the fixed snapshot.
func ctoUIModel(w, h int) Model {
	src := &fakeSource{snap: fakeSnapshot(), events: fakeEvents()}
	src.usage, src.counts, src.tops = fakeUsage(), fakeCounts(), fakeTops()
	m := New(src)
	m.loc, m.now = time.UTC, func() time.Time { return t0 }
	m = send(m, tea.WindowSizeMsg{Width: w, Height: h})
	return settle(refresh(m, src))
}

func TestCTOUIShowAndNotice(t *testing.T) {
	m := ctoUIModel(120, 40)
	m = send(m, protocol.UIRequest{Tab: "sessions", Select: "strategies", Filter: "strategies", Why: "check work"})
	if m.tab != sessionsTab || m.selected != "s_0000000000000002" || m.filter != "strategies" || m.notice.text != "CTO: check work" {
		t.Fatalf("sessions: %+v", m)
	}
	// The Graph tab is gone, so a request for it leaves the screen as it is.
	m = send(m, protocol.UIRequest{Tab: "graph", Select: "shop", Why: "inspect"})
	if m.tab != sessionsTab || m.notice.text != "CTO: inspect" || !strings.Contains(m.testView(), "CTO: inspect") {
		t.Fatalf("graph: %d %q", m.tab, m.notice.text)
	}
	m = send(m, protocol.UIRequest{Tab: "quotas", Why: "quota"})
	if m.tab != quotasTab || !strings.Contains(m.testView(), "CTO: quota") {
		t.Fatalf("quotas: %d", m.tab)
	}
	m = send(m, protocol.UIRequest{Text: "hello"})
	if m.notice.text != "CTO: hello" {
		t.Fatalf("notice: %q", m.notice.text)
	}
}

func TestCTONoticeVisibleInOverlayAndOneLine(t *testing.T) {
	m := ctoUIModel(80, 24)
	m.help = true
	m = send(m, protocol.UIRequest{Text: strings.Repeat("long notice ", 30)})
	if !strings.Contains(m.testView(), "CTO: long notice") {
		t.Fatal("notice missing from overlay")
	}
	if line, ok := m.noticeLine(80); !ok || strings.Contains(line, "\n") {
		t.Fatal("CTO notice wrapped")
	}
}

func TestCTOUISelectsOfflineSession(t *testing.T) {
	m := ctoUIModel(120, 40)
	m = send(m, protocol.UIRequest{Tab: "sessions", Select: "old-session"})
	if m.selected != "s_0000000000000006" {
		t.Fatalf("offline selection: %s", m.selected)
	}
}

func TestCTOUISelectOverridesActiveFilter(t *testing.T) {
	m := ctoUIModel(120, 40)
	m.activeOnly = true
	m.snap.Agents[1].LastSeen = t0.Add(-2 * time.Hour).Unix()
	m = send(m, protocol.UIRequest{Tab: "sessions", Select: "strategies"})
	if m.selected != "s_0000000000000002" {
		t.Fatalf("selected %s while active filter set", m.selected)
	}
}

func TestHerdrOpenNoticeHasNoCTOPrefix(t *testing.T) {
	m := ctoUIModel(80, 24)
	var q protocol.UIRequest
	if err := json.Unmarshal([]byte(`{"text":"opened garden in herdr","herdr_opened":true}`), &q); err != nil {
		t.Fatal(err)
	}
	m = send(m, q)
	if m.notice.text != "opened garden in herdr" {
		t.Fatalf("notice %q", m.notice.text)
	}
}

func TestDaemonFallbackNoticeHasNoCTOPrefix(t *testing.T) {
	m := ctoUIModel(80, 24)
	var q protocol.UIRequest
	if err := json.Unmarshal([]byte(`{"text":"Herdr was not found; install it","daemon_notice":true}`), &q); err != nil {
		t.Fatal(err)
	}
	m = send(m, q)
	if m.notice.text != "Herdr was not found; install it" {
		t.Fatalf("notice %q", m.notice.text)
	}
}
