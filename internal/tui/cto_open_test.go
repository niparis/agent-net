package tui

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/niparis/agent-net/internal/protocol"
)

// ctoNameFake is a source whose CTO has the title given. It counts the reads
// of the CTO's settings and of its session text.
type ctoNameFake struct {
	*fakeSource
	title         string
	settingsReads int
	textReads     int
}

func (f *ctoNameFake) CTOSettings(context.Context) (protocol.CTOSettings, error) {
	f.settingsReads++
	return protocol.CTOSettings{Title: f.title, Harness: "opencode", Model: "fake/m1"}, nil
}

func (f *ctoNameFake) SessionText(ctx context.Context, q protocol.TextQuery) (protocol.TextPage, error) {
	f.textReads++
	return f.fakeSource.SessionText(ctx, q)
}

// ctoOpenModel is the Sessions screen. With withCTO the CTO network session is
// on the Mac group; without it the screen is a cold start with no CTO row.
func ctoOpenModel(t *testing.T, withCTO bool) (Model, *fakeSource) {
	t.Helper()
	snap := fakeSnapshot()
	if withCTO {
		snap.Agents = append(snap.Agents, agent("s_cto", "n_mac", "Mac", "cto", "CTO", nil))
	}
	src := &fakeSource{snap: snap, events: fakeEvents(), usage: fakeUsage(), counts: fakeCounts(), tops: fakeTops()}
	m := New(src)
	m.loc, m.now = time.UTC, func() time.Time { return t0 }
	m = send(m, tea.WindowSizeMsg{Width: 120, Height: 34})
	m = settle(refresh(m, src))
	// The herdr pane this terminal runs in. The daemon decides how to enter
	// the CTO from it (decision 0046); the screen only passes it on.
	m.herdrSocket = filepath.Join(t.TempDir(), "herdr.sock")
	m.herdrPaneID = "p_1"
	return m, src
}

// c enters the CTO with the session_enter request that Enter on its row sends,
// carrying this terminal's herdr pane, and selects the CTO row.
func TestCOpensTheCTOThroughSessionEnter(t *testing.T) {
	m, src := ctoOpenModel(t, true)
	next, cmd := m.Update(tea.KeyPressMsg{Text: "c", Code: 'c'})
	m = next.(Model)
	if cmd == nil {
		t.Fatal("c did not ask the daemon how to enter the CTO")
	}
	runCmds(cmd)
	if len(src.enters) != 1 {
		t.Fatalf("c sent %d session_enter requests, want 1", len(src.enters))
	}
	got := src.enters[0]
	if got.SessionID != "s_cto" || got.HerdrSocket != m.herdrSocket || got.HerdrPaneID != "p_1" {
		t.Fatalf("session_enter = %+v, want the CTO row with this herdr pane", got)
	}
	if m.selected != "s_cto" {
		t.Fatalf("c left the selection on %q", m.selected)
	}
}

// On a cold start the CTO has no row yet. c then asks for the fixed CTO name,
// which the daemon resolves.
func TestCOpensTheCTOOnColdStart(t *testing.T) {
	m, src := ctoOpenModel(t, false)
	next, cmd := m.Update(tea.KeyPressMsg{Text: "c", Code: 'c'})
	m = next.(Model)
	if cmd == nil {
		t.Fatal("c did not ask the daemon how to enter the CTO on a cold start")
	}
	runCmds(cmd)
	if len(src.enters) != 1 || src.enters[0].SessionID != protocol.CTONodeName {
		t.Fatalf("session_enter = %+v, want one request for %q", src.enters, protocol.CTONodeName)
	}
	if got := src.enters[0].HerdrPaneID; got != "p_1" {
		t.Fatalf("session_enter lost the herdr pane: %q", got)
	}
}

// c works from every tab, and it does not need a CTO box or any CTO method on
// the source.
func TestCOpensTheCTOFromEveryTab(t *testing.T) {
	for _, tab := range []string{"1", "2", "3", "4", "5"} {
		t.Run(tab, func(t *testing.T) {
			m, src := ctoOpenModel(t, true)
			m = keys(m, tab)
			_, cmd := m.Update(tea.KeyPressMsg{Text: "c", Code: 'c'})
			runCmds(cmd)
			if len(src.enters) != 1 || src.enters[0].SessionID != "s_cto" {
				t.Fatalf("session_enter = %+v, want one request for the CTO", src.enters)
			}
		})
	}
}

// The CTO's name is read on the fallback, not every second. Before the box
// went, an idle CTO tab read the timeline and the history each second as
// well: 64 reads a minute.
func TestCTONameIsReadOnTheFallbackOnly(t *testing.T) {
	src := &ctoNameFake{fakeSource: &fakeSource{snap: fakeSnapshot(), events: fakeEvents()}, title: "Atlas"}
	clock := t0
	m := New(src)
	m.loc, m.now = time.UTC, func() time.Time { return clock }
	m = send(m, tea.WindowSizeMsg{Width: 120, Height: 34})
	m = refresh(m, src)
	src.settingsReads, src.textReads = 0, 0
	tick := func() {
		clock = clock.Add(time.Second)
		if cmd := m.ctoNameTick(); cmd != nil {
			m = send(m, cmd())
		}
	}
	for i := 0; i < 60; i++ {
		tick()
	}
	if src.textReads != 0 {
		t.Fatalf("an idle minute read the CTO's session text %d times", src.textReads)
	}
	if src.settingsReads != 1 {
		t.Fatalf("an idle minute read the CTO's settings %d times, want 1 (the first read, then every five minutes)", src.settingsReads)
	}
	if got := m.ctoTitle(); got != "Atlas" {
		t.Fatalf("ctoTitle() = %q, want Atlas", got)
	}
	// A rename has no topic, so the fallback is what shows it, five minutes on.
	src.title = "Borg"
	for i := 0; i < 5*60; i++ {
		tick()
	}
	if got := m.ctoTitle(); got != "Borg" {
		t.Fatalf("after the fallback ctoTitle() = %q, want Borg", got)
	}
}

// Without the box, no screen keeps a CTO strip: every tab gets the rows back,
// and the frame is exactly the terminal height.
func TestNoCTOBoxOnAnyTab(t *testing.T) {
	names := []string{"sessions", "graph", "quotas", "messages", "settings"}
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		for i, name := range names {
			t.Run(fmt.Sprintf("%s_%dx%d", name, size[0], size[1]), func(t *testing.T) {
				m, _ := ctoOpenModel(t, true)
				m = send(m, tea.WindowSizeMsg{Width: size[0], Height: size[1]})
				m = keys(m, fmt.Sprint(i+1))
				view := m.testView()
				plain := ansi.Strip(view)
				// The session Enter hint may say "ctrl+] back" for a handover, so
				// the check looks for the box's own border and hint line.
				if strings.Contains(plain, "╭─CTO") || strings.Contains(plain, "c: open the") {
					t.Fatalf("the CTO strip is still on screen:\n%s", plain)
				}
				if got := strings.Count(plain, "\n") + 1; got != size[1] {
					t.Fatalf("frame has %d rows, want %d", got, size[1])
				}
				golden(t, fmt.Sprintf("no_cto_box_%s_%dx%d", name, size[0], size[1]), view)
			})
		}
	}
}

// runCmds runs a command and the commands of a batch, without following the
// messages they return.
func runCmds(cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	if batch, ok := cmd().(tea.BatchMsg); ok {
		for _, c := range batch {
			runCmds(c)
		}
	}
}
