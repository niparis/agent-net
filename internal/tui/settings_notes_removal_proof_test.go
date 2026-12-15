package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/niparis/agent-net/internal/protocol"
)

func TestSettingsWithoutGatewayNotesFrames(t *testing.T) {
	for _, size := range []struct{ w, h int }{{80, 24}, {120, 34}} {
		m := keys(newModel(size.w, size.h), "5")
		m, _ = m.onAppsResult(appsResult{op: "apps.list", raw: []byte(`{"apps":[]}`)})
		next, _ := m.Update(settingValuesMsg{rows: []protocol.SettingView{{Key: "charter.wake_on_message", Value: []byte(`"off"`), Source: "network"}}})
		m = next.(Model)
		m = selectSettingsKind(m, "setting-repo")
		frame := ansi.Strip(m.testView())
		if !strings.Contains(frame, "Working rules and guidance") || strings.Contains(frame, "The notes agents keep.") {
			t.Fatalf("%dx%d: settings frame: %s", size.w, size.h, frame)
		}
		writeProofFrame(t, "settings-without-notes", size.w, size.h, "open", "open Settings and select Working rules and guidance", "working rules are shown without the removed Notes section", frame)
	}
}
