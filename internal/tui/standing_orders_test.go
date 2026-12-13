package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/niparis/agent-net/internal/protocol"
)

type standingFake struct {
	fakeSource
	notes []protocol.StandingOrder
	calls []protocol.StandingOrdersRequest
}

func (f *standingFake) Call(_ context.Context, op string, params any) (json.RawMessage, error) {
	if op != protocol.OpStandingOrders {
		return json.RawMessage(`[]`), nil
	}
	q := params.(protocol.StandingOrdersRequest)
	f.calls = append(f.calls, q)
	var res protocol.StandingOrdersResult
	res.Notes = f.notes
	switch {
	case q.Restore != nil:
		f.notes = append(f.notes, *q.Restore)
		res.Notes = f.notes
	case q.Action == protocol.StandingActionRemove:
		for i, o := range f.notes {
			if o.ID == q.ID {
				cp := o
				res.Order = &cp
				f.notes = append(f.notes[:i], f.notes[i+1:]...)
				res.Notes = f.notes
			}
		}
	}
	return json.Marshal(res)
}

func runStanding(t *testing.T, m Model, cmd tea.Cmd) Model {
	t.Helper()
	if cmd == nil {
		t.Fatal("no command")
	}
	next, _ := m.Update(cmd())
	return next.(Model)
}

// The owner sees the notes agents keep in Settings, with their scope
// and kind, sees which ones nobody used for 30 days, and deletes one
// with x. The frames are the text the owner reads at 80x24 and 120x34.
func TestSettingsListsNotesWithScopeKindAndStaleFlagAndDeletes(t *testing.T) {
	notes := []protocol.StandingOrder{
		{ID: "so_n1", Name: "deploy-order", Description: "what ships first", Kind: "fact", Scope: "project", ScopeRef: "demo", SavedAt: 1700000000, Source: protocol.StandingSourceAgent},
		{ID: "so_n2", Name: "report-style", Description: "short plain words", Kind: "feedback", Scope: "owner", SavedAt: 1700000000, Source: protocol.StandingSourceAgent, Stale: true},
	}
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		f := &standingFake{fakeSource: fakeSource{snap: fakeSnapshot()}, notes: append([]protocol.StandingOrder(nil), notes...)}
		m := newModel(size[0], size[1])
		m.src = f
		m.tab = settingsTab
		m = runStanding(t, m, m.loadStandingOrders())
		// The last row is selected, so the list is on screen down to it.
		m.settingsRow = len(m.settingsItems()) - 1
		for i, row := range m.settingsItems() {
			if row.kind == "note" {
				m.settingsRow = i
			}
		}
		view := ansi.Strip(m.testView())
		for _, want := range []string{"Notes", "Note [fact] deploy-order", "(project demo)", "Note [feedback] report-style", "(owner)", "unused 30 days"} {
			if !strings.Contains(view, want) {
				t.Errorf("%dx%d lacks %q:\n%s", size[0], size[1], want, view)
			}
		}
		golden(t, fmt.Sprintf("settings_notes_%dx%d", size[0], size[1]), m.testView())
	}

	f := &standingFake{fakeSource: fakeSource{snap: fakeSnapshot()}, notes: append([]protocol.StandingOrder(nil), notes...)}
	m := newModel(120, 34)
	m.src = f
	m.tab = settingsTab
	m = runStanding(t, m, m.loadStandingOrders())
	m = selectSettingsKind(m, "note")
	m, cmd := press(m, keyRunes("x"))
	m = runStanding(t, m, cmd)
	last := f.calls[len(f.calls)-1]
	if last.Action != protocol.StandingActionRemove || last.ID != "so_n1" || len(m.notes) != 1 {
		t.Fatalf("delete note: %+v notes=%+v", last, m.notes)
	}
	m, cmd = press(m, keyRunes("u"))
	m = runStanding(t, m, cmd)
	if last = f.calls[len(f.calls)-1]; last.Restore == nil || last.Restore.Name != "deploy-order" {
		t.Fatalf("undo must carry the whole note: %+v", last)
	}
}
