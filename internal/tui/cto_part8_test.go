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

const ctoTestSession = "s_00000000000000c0"

// ctoSnapshot is the fixture with the CTO network session in the Mac group.
func ctoSnapshot() Snapshot {
	snap := fakeSnapshot()
	snap.Agents = append(snap.Agents, agent(ctoTestSession, "n_mac", "Mac", "cto", "CTO", func(a *protocol.AgentView) {
		a.Title = "CTO"
		a.Status = "idle"
	}))
	return snap
}

// ctoPart8Model is the Sessions screen with the CTO row, named title.
func ctoPart8Model(w, h int, title string) Model {
	snap := ctoSnapshot()
	src := &fakeSource{snap: snap, events: fakeEvents(), usage: fakeUsage(), counts: fakeCounts(), tops: fakeTops()}
	m := New(src)
	m.loc, m.now = time.UTC, func() time.Time { return t0 }
	m = send(m, tea.WindowSizeMsg{Width: w, Height: h})
	m = settle(refresh(m, src))
	m.ctoName = title
	return quietFixtures(m)
}

func TestCTOSessionsRowShowsTheOwnersTitle(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		m := ctoPart8Model(size[0], size[1], "Atlas")
		m.filter = "CTO" // keep the machine group and the one row in view
		m.ensureSelection()
		m.fixScroll()
		view := m.testView()
		plain := ansi.Strip(view)
		if !strings.Contains(plain, "Atlas") {
			t.Fatalf("%dx%d: the row does not show the owner's title:\n%s", size[0], size[1], plain)
		}
		if !strings.Contains(plain, "Mac (here)") {
			t.Fatalf("%dx%d: the CTO row left its machine group:\n%s", size[0], size[1], plain)
		}
		golden(t, fmt.Sprintf("sessions_cto_%dx%d", size[0], size[1]), view)
	}
}

// Enter on the CTO row and c ask the daemon for the same plan.
func TestEnterOnTheCTORowAndCGiveTheSamePlan(t *testing.T) {
	snap := ctoSnapshot()
	src := &fakeSource{snap: snap, enterPlan: protocol.EnterPlan{Argv: []string{"fake-cto"}, Note: "same"}}
	m := New(src)
	m.loc, m.now = time.UTC, func() time.Time { return t0 }
	m.snap = snap
	m.ctoName = "Atlas"
	m.activeOnly = false
	m.selected = ctoTestSession
	m.ensureSelection()

	_, rowCmd := m.startEnter()
	if rowCmd == nil {
		t.Fatal("Enter on the CTO row did not ask for a plan")
	}
	row := rowCmd().(enterMsg)

	_, keyCmd := m.Update(tea.KeyPressMsg{Text: "c", Code: 'c'})
	if keyCmd == nil {
		t.Fatal("c did not ask for a plan")
	}
	key := keyCmd().(enterMsg)

	if len(src.enters) != 2 || src.enters[0].SessionID != ctoTestSession || src.enters[1].SessionID != ctoTestSession {
		t.Fatalf("session_enter requests: %+v", src.enters)
	}
	if fmt.Sprint(row.plan.Argv) != fmt.Sprint(key.plan.Argv) || row.plan.Note != key.plan.Note {
		t.Fatalf("different plans: row %+v c %+v", row.plan, key.plan)
	}
}
