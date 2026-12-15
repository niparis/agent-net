package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

func TestGraphHistoryRemovedProofScenario(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		for _, step := range []string{"open", "scroll"} {
			m := openMap(t, mapModel(size[0], size[1], richGraph()))
			m.mp.selected = "tenebrae"
			if step == "scroll" {
				m = keys(m, "ctrl+d")
				for i := 0; i < 8 && !strings.Contains(ansi.Strip(m.testView()), "autonomy           wake"); i++ {
					m = keys(m, "ctrl+d")
				}
			}
			frame := ansi.Strip(m.testView())
			if !strings.Contains(frame, "tenebrae") || strings.Contains(frame, "RECENT") {
				t.Fatalf("%dx%d %s:\n%s", size[0], size[1], step, frame)
			}
			if step == "scroll" && !strings.Contains(frame, "autonomy           wake") {
				t.Fatalf("rules missing:\n%s", frame)
			}
			action := "open Graph and select tenebrae"
			if step == "scroll" {
				action += "; scroll to Rules"
			}
			writeProofFrame(t, "graph-history-removed", size[0], size[1], step, action, "the graph card without a recent history row; locale C, UTC, terminal cells, fixed sample data", frame)
		}
	}
}
