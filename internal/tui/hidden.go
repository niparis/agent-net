package tui

import (
	"context"
	"sort"

	tea "charm.land/bubbletea/v2"
	"github.com/niparis/agent-net/internal/protocol"
)

func (m Model) hiddenItems() protocol.HiddenItems {
	items := protocol.HiddenItems{}
	for id := range m.hiddenSessions {
		items.Sessions = append(items.Sessions, id)
	}
	for name := range m.hiddenNodes {
		items.Nodes = append(items.Nodes, name)
	}
	sort.Strings(items.Sessions)
	sort.Strings(items.Nodes)
	return items
}

func (m *Model) setHiddenItems(items protocol.HiddenItems) {
	m.hiddenSessions = make(map[string]bool, len(items.Sessions))
	for _, id := range items.Sessions {
		m.hiddenSessions[id] = true
	}
	m.hiddenNodes = make(map[string]bool, len(items.Nodes))
	for _, name := range items.Nodes {
		m.hiddenNodes[name] = true
	}
}

func (m Model) hiddenItemsCmd(items protocol.HiddenItems) tea.Cmd {
	src := m.src
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), Timeout)
		defer cancel()
		updated, err := src.SetHiddenItems(ctx, items)
		return hiddenItemsMsg{items: updated, err: err}
	}
}

func (m Model) toggleHiddenSession() (tea.Model, tea.Cmd) {
	if m.selected == "" {
		return m, nil
	}
	a, ok := m.agentByID(m.selected)
	if !ok || protocol.IsOwner(a.Harness) {
		return m, nil
	}
	items := m.hiddenItems()
	if m.hiddenSessions[a.SessionID] {
		items.Sessions = removeString(items.Sessions, a.SessionID)
	} else {
		items.Sessions = append(items.Sessions, a.SessionID)
	}
	return m, m.hiddenItemsCmd(items)
}

func removeString(items []string, value string) []string {
	out := items[:0]
	for _, item := range items {
		if item != value {
			out = append(out, item)
		}
	}
	return out
}
