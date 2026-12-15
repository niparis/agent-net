package tui

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/niparis/agent-net/internal/protocol"
)

func flatSettingsProofModel(w, h int) (Model, *settingsValuesTestSource) {
	src := &settingsValuesTestSource{fakeSource: &fakeSource{snap: fakeSnapshot()}}
	m := New(src)
	m.loc = time.UTC
	m.now = func() time.Time { return t0 }
	m = send(m, tea.WindowSizeMsg{Width: w, Height: h})
	m = quietFixtures(settle(refresh(m, src)))
	m.tab = settingsTab
	m.settingValues = []protocol.SettingView{{Key: "sessions.compaction_threshold_percent", Description: "Compact when context reaches this percent.", Levels: []string{"network", "repo", "agent"}, Live: true, Value: json.RawMessage(`70`), Source: "network"}}
	return selectSettingsKind(m, "setting-value"), src
}

func flatSettingsProofType(m Model) Model {
	next, _ := m.settingsKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)
	for _, key := range []tea.KeyPressMsg{{Code: tea.KeyBackspace}, {Code: tea.KeyBackspace}, {Code: '6', Text: "6"}, {Code: '5', Text: "5"}} {
		next, _ = m.settingValueKey(key)
		m = next.(Model)
	}
	return m
}

func TestFlatSettingsFrames(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		w, h := size[0], size[1]
		m, _ := flatSettingsProofModel(w, h)
		frame := ansi.Strip(m.testView())
		if !strings.Contains(frame, "sessions.compaction_threshold_percent") || strings.Contains(frame, "No changes yet") || strings.Contains(frame, "review their history") || strings.Contains(frame, "loading…") {
			t.Fatalf("open: %s", frame)
		}
		writeProofFrame(t, "flat-settings", w, h, "open", "open Settings and select the compaction setting", "value and source are shown without history", frame)

		m, _ = flatSettingsProofModel(w, h)
		m = flatSettingsProofType(m)
		frame = ansi.Strip(m.testView())
		if !strings.Contains(frame, "65") {
			t.Fatalf("type: %s", frame)
		}
		writeProofFrame(t, "flat-settings", w, h, "type", "open the value and type 65", "the new JSON value is visible", frame)

		m, src := flatSettingsProofModel(w, h)
		m = flatSettingsProofType(m)
		next, cmd := m.settingValueKey(tea.KeyPressMsg{Code: tea.KeyEnter})
		m = next.(Model)
		if cmd == nil {
			t.Fatal("save command missing")
		}
		msg := cmd()
		if len(src.write.Changes) != 1 || string(src.write.Changes[0].Value) != "65" {
			t.Fatalf("save: %+v", src.write)
		}
		next, _ = m.Update(msg)
		m = next.(Model)
		updated := m.settingValues[0]
		updated.Value = json.RawMessage(`65`)
		next, _ = m.Update(settingValuesMsg{rows: []protocol.SettingView{updated}})
		m = next.(Model)
		frame = ansi.Strip(m.testView())
		if !strings.Contains(frame, "65") || !strings.Contains(frame, "Saved") {
			t.Fatalf("save frame: %s", frame)
		}
		writeProofFrame(t, "flat-settings", w, h, "save", "save the value and receive the updated snapshot", "the value 65 and save notice are visible", frame)
	}
}
