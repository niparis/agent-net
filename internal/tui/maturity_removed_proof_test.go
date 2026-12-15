package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

// The Graph card and the charter form lose the maturity level: no level badge
// in the card title, no maturity_note field, no "maturity default" rule marks,
// and no maturity fields in the form. Each step starts from a fresh model.
func TestMaturityRemovedProofScenario(t *testing.T) {
	open := func(t *testing.T, w, h int) Model {
		t.Helper()
		m := openMap(t, mapModel(w, h, richGraph()))
		m.mp.selected = "tenebrae"
		return m
	}
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		w, h := size[0], size[1]

		card := ansi.Strip(open(t, w, h).testView())
		if !strings.Contains(card, "tenebrae  autonomy: wake") || strings.Contains(card, "maturity") {
			t.Fatalf("%dx%d: card title or charter still names a maturity:\n%s", w, h, card)
		}
		writeProofFrame(t, "maturity-removed", w, h, "card",
			"open Graph, select tenebrae",
			"the title has no maturity badge and the charter has no maturity_note", card)

		m := open(t, w, h)
		for i := 0; i < 8 && !strings.Contains(ansi.Strip(m.testView()), "autonomy           wake"); i++ {
			m = keys(m, "ctrl+d")
		}
		rules := ansi.Strip(m.testView())
		if !strings.Contains(rules, "worker_sandbox") || strings.Contains(rules, "maturity") {
			t.Fatalf("%dx%d: rules missing or still marked by maturity:\n%s", w, h, rules)
		}
		writeProofFrame(t, "maturity-removed", w, h, "rules",
			"open Graph, select tenebrae, scroll to Rules with ctrl+d",
			"each rule is marked default or owner override, never maturity default", rules)

		m = keys(open(t, w, h), "e")
		if m.mode != modeCharterForm {
			t.Fatalf("%dx%d: e did not open the charter form", w, h)
		}
		form := ansi.Strip(m.testView())
		if !strings.Contains(form, "Charter: repo tenebrae") || strings.Contains(form, "maturity") {
			t.Fatalf("%dx%d: charter form missing or still lists maturity:\n%s", w, h, form)
		}
		writeProofFrame(t, "maturity-removed", w, h, "form",
			"open Graph, select tenebrae, press e",
			"the repo form lists purpose, refuses and rules, with no maturity fields", form)
	}
}
