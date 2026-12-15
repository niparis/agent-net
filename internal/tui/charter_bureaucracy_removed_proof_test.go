package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

// The card's rules lose the dead judge_consumers setting, and the charter form
// loses the per-field prose guide.
func TestCharterBureaucracyRemovedProofScenario(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		m := openMap(t, mapModel(size[0], size[1], richGraph()))
		m.mp.selected = "tenebrae"
		for i := 0; i < 8 && !strings.Contains(ansi.Strip(m.testView()), "deploy_rule"); i++ {
			m = keys(m, "ctrl+d")
		}
		card := ansi.Strip(m.testView())
		if !strings.Contains(card, "deploy_rule") {
			t.Fatalf("%dx%d: rules did not come into view:\n%s", size[0], size[1], card)
		}
		if strings.Contains(card, "judge_consumers") {
			t.Fatalf("%dx%d: the dead setting is still on the card:\n%s", size[0], size[1], card)
		}
		writeProofFrame(t, "charter-bureaucracy-removed", size[0], size[1], "rules",
			"open Graph, select tenebrae, scroll to Rules",
			"the five effective settings, with no judge_consumers line", card)

		m = keys(m, "e")
		if m.mode != modeCharterForm {
			t.Fatalf("%dx%d: e did not open the charter form", size[0], size[1])
		}
		form := ansi.Strip(m.testView())
		if !strings.Contains(form, "Charter: repo tenebrae") || !strings.Contains(form, "purpose") {
			t.Fatalf("%dx%d: charter form missing:\n%s", size[0], size[1], form)
		}
		for _, gone := range []string{"What the project is.", "Read by", "Good:"} {
			if strings.Contains(form, gone) {
				t.Fatalf("%dx%d: the prose guide is still in the form (%q):\n%s", size[0], size[1], gone, form)
			}
		}
		writeProofFrame(t, "charter-bureaucracy-removed", size[0], size[1], "form",
			"select tenebrae on Graph and press e",
			"the attribute list and input, with no per-field prose guide", form)
	}
}
