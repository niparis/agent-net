package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
	"github.com/niparis/agent-net/internal/settingsview"
)

// TestSettingsTabKeepsOnlyKeptSettings proves the Settings tab lists the kept
// recipe keys and the resolved pipeline, and none of the keys the 2026-12-12
// cut made fixed code values.
func TestSettingsTabKeepsOnlyKeptSettings(t *testing.T) {
	rows, err := settingsview.Views(settings.Snapshot{Revision: 1}, nil, protocol.SettingsReadRequest{}, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		w, h := size[0], size[1]
		m := quietFixtures(newModel(w, h))
		m.tab = settingsTab
		m.settingValues = rows
		items := m.settingsItems()
		all := ""
		for i, item := range items {
			all += item.text + "\n"
			if item.kind == "setting-value" && i > 0 && strings.HasPrefix(item.text, "delivery.pipeline:") {
				m.settingsRow = i
			}
		}
		for _, key := range []string{"delivery.pipeline", "delivery.pipeline.merge.requires", "workers.max_per_machine", "sessions.compaction_threshold_percent"} {
			if !strings.Contains(all, key) {
				t.Errorf("%dx%d: kept setting %s is missing", w, h, key)
			}
		}
		for _, key := range []string{"guidance.intro_text", "workers.brief_preamble", "delivery.worker_branch_prefix", "messages.inbox_limit"} {
			if strings.Contains(all, key) {
				t.Errorf("%dx%d: cut setting %s is still listed", w, h, key)
			}
		}
		frame := ansi.Strip(m.testView())
		t.Logf("settings tab %dx%d:\n%s", w, h, frame)
		if !strings.Contains(frame, "delivery.pipeline: resolved steps") {
			t.Errorf("%dx%d: resolved pipeline row is not on screen", w, h)
		}
	}
}
