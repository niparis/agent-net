package tui

import (
	"context"
	"encoding/json"
	"fmt"

	tea "charm.land/bubbletea/v2"
	"github.com/niparis/agent-net/internal/protocol"
)

// Notes: the gateway notes the agents keep (decision 0158). The gateway keeps
// them in the standing_orders table, which once also held the owner's standing
// orders. Section 6 of Settings lists them with their scope and kind: x deletes
// the selected one and u puts the last deleted one back.

type standingMsg struct {
	notes  []protocol.StandingOrder
	loaded bool
	notice string
	err    error
	// removed is the note a remove call deleted, kept for u (undo).
	removed *protocol.StandingOrder
}

func (m Model) standingItems() []settingsItem {
	items := []settingsItem{}
	for i, n := range m.notes {
		items = append(items, settingsItem{5, "note", i, noteLine(n)})
	}
	return items
}

// noteLine is one gateway note in the list: kind, name, description, the scope
// it belongs to. A note nobody used for 30 days says
// so, so the owner can review it. Nothing is deleted by age.
func noteLine(n protocol.StandingOrder) string {
	scope := n.Scope
	if n.ScopeRef != "" {
		scope += " " + n.ScopeRef
	}
	line := fmt.Sprintf("Note [%s] %s: %s  (%s)", sanitize(n.Kind), sanitize(n.Name), sanitize(n.Description), sanitize(scope))
	if n.Stale {
		line += "  unused 30 days"
	}
	return line
}

func (m Model) loadStandingOrders() tea.Cmd {
	return m.standingCall(protocol.StandingOrdersRequest{Action: protocol.StandingActionList}, "")
}

func (m Model) standingCall(q protocol.StandingOrdersRequest, notice string) tea.Cmd {
	src, ok := m.src.(localCaller)
	return func() tea.Msg {
		if !ok {
			return standingMsg{err: fmt.Errorf("unavailable")}
		}
		ctx, cancel := context.WithTimeout(context.Background(), Timeout)
		defer cancel()
		raw, err := src.Call(ctx, protocol.OpStandingOrders, q)
		if err != nil {
			return standingMsg{err: err}
		}
		var res protocol.StandingOrdersResult
		if err = json.Unmarshal(raw, &res); err != nil {
			return standingMsg{err: err}
		}
		out := standingMsg{notes: res.Notes, loaded: true, notice: notice}
		if q.Action == protocol.StandingActionRemove {
			out.removed = res.Order
		}
		return out
	}
}

func (m Model) onStanding(msg standingMsg) (tea.Model, tea.Cmd) {
	if msg.err != nil {
		m.failErr(msg.err, "Notes: "+explain(msg.err))
		return m, nil
	}
	if msg.loaded {
		m.notes = msg.notes
	}
	if msg.removed != nil {
		m.standingRemoved = msg.removed
	}
	if msg.notice != "" {
		m.say(msg.notice)
	}
	items := m.settingsItems()
	m.settingsRow = min(m.settingsRow, len(items)-1)
	return m, nil
}

// standingKey handles x (delete) and u (undo the last deletion) in the notes
// section.
func (m Model) standingKey(action string, item settingsItem) (tea.Model, tea.Cmd) {
	switch action {
	case "revoke":
		if item.kind != "note" || item.index >= len(m.notes) {
			return m, nil
		}
		return m, m.standingCall(protocol.StandingOrdersRequest{Action: protocol.StandingActionRemove, ID: m.notes[item.index].ID}, "Note deleted. Press u to put it back.")
	case "url":
		if m.standingRemoved == nil {
			m.fail("No deleted note to put back.")
			return m, nil
		}
		back := m.standingRemoved
		m.standingRemoved = nil
		return m, m.standingCall(protocol.StandingOrdersRequest{Restore: back}, "Put back.")
	}
	return m, nil
}
