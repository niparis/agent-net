package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

// The four tab frames show what the owner sees after the Graph tab is gone
// (decision 0234): the bar names Sessions, Quotas, Messages and Settings, key
// 5 does nothing, and the help overlay has no Graph section.
func TestFourTabsProofScenario(t *testing.T) {
	for _, size := range [][2]int{{120, 34}, {80, 24}} {
		w, h := size[0], size[1]
		m := newModel(w, h)

		open := ansi.Strip(m.testView())
		bar := ansi.Strip(m.titleLine(w))
		for _, want := range []string{"1 Sessions", "2 Quotas", "3 Messages", "4 Settings"} {
			if !strings.Contains(bar, want) {
				t.Fatalf("%dx%d: the tab bar is missing %q: %q", w, h, want, bar)
			}
		}
		if strings.Contains(bar, "Graph") {
			t.Fatalf("%dx%d: the tab bar still shows Graph: %q", w, h, bar)
		}
		writeProofFrame(t, "four-tabs", w, h, "open", "open agent-net tui",
			"four tabs: 1 Sessions, 2 Quotas, 3 Messages, 4 Settings", open)

		m = keys(m, "2")
		if m.tab != quotasTab {
			t.Fatalf("%dx%d: 2 opened tab %d", w, h, m.tab)
		}
		writeProofFrame(t, "four-tabs", w, h, "key-2", "press 2",
			"Quotas is the second tab", ansi.Strip(m.testView()))

		m = keys(m, "3")
		if m.tab != messagesTab {
			t.Fatalf("%dx%d: 3 opened tab %d", w, h, m.tab)
		}
		writeProofFrame(t, "four-tabs", w, h, "key-3", "press 3",
			"Messages is the third tab", ansi.Strip(m.testView()))

		m = keys(m, "4")
		if m.tab != settingsTab {
			t.Fatalf("%dx%d: 4 opened tab %d", w, h, m.tab)
		}
		writeProofFrame(t, "four-tabs", w, h, "key-4", "press 4",
			"Settings is the fourth tab", ansi.Strip(m.testView()))

		m = keys(m, "5")
		if m.tab != settingsTab {
			t.Fatalf("%dx%d: 5 changed the tab to %d", w, h, m.tab)
		}

		m = keys(m, "1", "?")
		help := ansi.Strip(m.testView())
		if !strings.Contains(help, "Keys · Sessions") {
			t.Fatalf("%dx%d: help did not open on Sessions:\n%s", w, h, help)
		}
		m.helpAll = true
		all := ansi.Strip(strings.Join(m.helpContent(w), "\n"))
		if strings.Contains(all, "Graph") || strings.Contains(all, "Agent card") {
			t.Fatalf("%dx%d: the help still lists the Graph:\n%s", w, h, all)
		}
		writeProofFrame(t, "four-tabs", w, h, "help", "press 1 then ?",
			"the Sessions keys, with no Graph or Agent card section", help)
	}
}
