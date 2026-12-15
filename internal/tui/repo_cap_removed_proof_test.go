package tui

import (
	"github.com/charmbracelet/x/ansi"
	"strings"
	"testing"
)

func TestRepoCapRemovedFrames(t *testing.T) {
	for _, size := range []struct{ w, h int }{{80, 24}, {120, 34}} {
		m, _ := workerModel(size.w, size.h)
		m = quietFixtures(m)
		frame := ansi.Strip(m.testView())
		if strings.Contains(frame, "agents per repo:") || strings.Contains(frame, "over max") {
			t.Fatal(frame)
		}
		writeProofFrame(t, "repo-cap-removed", size.w, size.h, "open-sessions", "open Sessions", "sessions shown without repo cap warnings", frame)
		v := leadGraphFixture()
		v.Nodes[0].AgentCount = 4
		m = mapModel(size.w, size.h, v)
		m.applyMap(mapMsg{view: v, at: t0})
		m.tab = graphTab
		m.mp.selected = "cogforge"
		m.mapOn = true
		frame = ansi.Strip(m.testView())
		if strings.Contains(frame, "over max") || strings.Contains(frame, "agents 4/") {
			t.Fatal(frame)
		}
		writeProofFrame(t, "repo-cap-removed", size.w, size.h, "open-repo", "open Graph and select cogforge", "repo card shown without cap warning", frame)
	}
}
