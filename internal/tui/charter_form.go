package tui

import (
	"context"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"github.com/niparis/agent-net/internal/protocol"
)

// charterForm edits the single flat plain-text purpose of a repo or agent.
type charterForm struct {
	level, scope string
	input        textinput.Model
	err          string
}
type charterSavedMsg struct{ err error }

func (m *Model) startCharterForm(n protocol.Node) {
	f := charterForm{level: "repo", scope: n.Name, input: newTextInput()}
	if n.Ref != nil {
		f.level, f.scope = n.Ref.Kind, n.Ref.ID
	}
	f.input.Prompt = ""
	f.input.CharLimit = protocol.CharterValueMaxBytes
	f.input.SetVirtualCursor(false)
	f.input.SetValue(n.Charter.Purpose)
	f.input.CursorEnd()
	m.charterForm = f
	m.mode = modeCharterForm
}

func (m Model) charterFormKey(k tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	f := &m.charterForm
	switch k.String() {
	case "esc":
		m.mode = modeNormal
		return m, nil
	case "enter":
		value := f.input.Value()
		if _, err := protocol.CleanCharterValue("purpose", value); err != nil {
			f.err = err.Error()
			return m, nil
		}
		q := protocol.CharterSetRequest{Level: f.level, Node: f.scope, Attr: "purpose", Value: value}
		src := m.src
		return m, func() tea.Msg {
			caller, ok := src.(localCaller)
			if !ok {
				return charterSavedMsg{ErrTooOld}
			}
			ctx, cancel := context.WithTimeout(context.Background(), Timeout)
			defer cancel()
			_, err := caller.Call(ctx, protocol.OpCharterSet, q)
			return charterSavedMsg{err}
		}
	}
	var cmd tea.Cmd
	f.input, cmd = f.input.Update(k)
	return m, cmd
}

func (m Model) charterFormView(w, rows int) []string {
	f := m.charterForm
	out := []string{
		section("Charter: "+f.level+" "+sanitize(f.scope), w),
		"  enter saves; empty clears; esc returns",
		clip("> purpose", w),
		"",
		clip(f.input.View(), w),
	}
	if f.err != "" {
		out = append(out, sBad.Render(clip(f.err, w)))
	}
	for len(out) < rows {
		out = append(out, "")
	}
	return out[:min(len(out), rows)]
}
