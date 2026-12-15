package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/niparis/agent-net/internal/protocol"
)

// The card's rules lose the dead judge_consumers setting, and the charter form
// loses the per-field prose guide.
func TestCharterBureaucracyRemovedProofScenario(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		m := openMap(t, mapModel(size[0], size[1], richGraph()))
		m.mp.selected = "tenebrae"
		for i := 0; i < 8 && !strings.Contains(ansi.Strip(m.testView()), "autonomy           wake"); i++ {
			m = keys(m, "ctrl+d")
		}
		card := ansi.Strip(m.testView())
		if !strings.Contains(card, "autonomy           wake") {
			t.Fatalf("%dx%d: rules did not come into view:\n%s", size[0], size[1], card)
		}
		for _, gone := range []string{"judge_consumers", "tests_before_merge"} {
			if strings.Contains(card, gone) {
				t.Fatalf("%dx%d: the dead setting %s is still on the card:\n%s", size[0], size[1], gone, card)
			}
		}
		writeProofFrame(t, "charter-bureaucracy-removed", size[0], size[1], "rules",
			"open Graph, select tenebrae, scroll to Rules",
			"the two effective settings, with no judge_consumers or tests_before_merge line", card)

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

// The Graph help no longer explains a sources map, and the card and the form
// show charter values without a level label.
func TestCharterProvenanceRemovedProofScenario(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		w, h := size[0], size[1]
		m := keys(graphModel(w, h), "?")
		found := false
		for i, line := range m.helpContent(w) {
			if strings.Contains(ansi.Strip(line), "Charter fields") {
				m.helpScroll, found = i, true
				break
			}
		}
		if !found {
			t.Fatalf("%dx%d: the help overlay has no charter fields", w, h)
		}
		help := ansi.Strip(m.testView())
		for _, line := range strings.Split(help, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "sources ") {
				t.Fatalf("%dx%d: the help still explains a sources map:\n%s", w, h, help)
			}
		}
		if !strings.Contains(help, "purpose") {
			t.Fatalf("%dx%d: the charter legend lost purpose:\n%s", w, h, help)
		}
		for _, line := range strings.Split(help, "\n") {
			trimmed := strings.TrimSpace(line)
			for _, gone := range []string{"accepts ", "refuses ", "rules ", "feature_requests ", "escalate "} {
				if strings.HasPrefix(trimmed, gone) {
					t.Fatalf("%dx%d: the charter legend still has %q:\n%s", w, h, gone, help)
				}
			}
		}
		writeProofFrame(t, "charter-provenance-removed", w, h, "legend",
			"open Graph help and scroll to Charter fields",
			"single flat purpose field in legend with no accepts, refuses, rules or sources", help)

		m = openMap(t, mapModel(w, h, richGraph()))
		m.mp.selected = "tenebrae"
		card := ansi.Strip(m.testView())
		for _, line := range strings.Split(card, "\n") {
			if strings.Contains(line, "(repo)") || strings.Contains(line, "(agent)") {
				t.Fatalf("%dx%d: the card still names a charter level:\n%s", w, h, card)
			}
			trimmed := strings.TrimSpace(line)
			for _, gone := range []string{"accepts ", "refuses ", "rules "} {
				if strings.HasPrefix(trimmed, gone) {
					t.Fatalf("%dx%d: the card still shows legacy field %q:\n%s", w, h, gone, card)
				}
			}
		}
		if !strings.Contains(card, "purpose") {
			t.Fatalf("%dx%d: the card lost purpose:\n%s", w, h, card)
		}
		writeProofFrame(t, "charter-provenance-removed", w, h, "card",
			"open Graph and select tenebrae",
			"single flat purpose field on card with no level labels", card)

		m = keys(m, "e")
		if m.mode != modeCharterForm {
			t.Fatalf("%dx%d: e did not open the charter form", w, h)
		}
		form := ansi.Strip(m.testView())
		for _, line := range strings.Split(form, "\n") {
			trimmed := strings.TrimSpace(line)
			for _, attr := range protocol.CharterAttributes {
				if strings.HasPrefix(trimmed, attr+" (") {
					t.Fatalf("%dx%d: the form still labels %s with its level:\n%s", w, h, attr, form)
				}
			}
		}
		for _, gone := range []string{"accepts", "refuses", "rules"} {
			if strings.Contains(form, gone) {
				t.Fatalf("%dx%d: the form still shows legacy field %q:\n%s", w, h, gone, form)
			}
		}
		writeProofFrame(t, "charter-provenance-removed", w, h, "form",
			"select tenebrae on Graph and press e",
			"single flat purpose field on form with no legacy fields or level labels", form)
	}
}
