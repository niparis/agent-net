package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

func TestCharterCardProofScenario(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		m := openMap(t, mapModel(size[0], size[1], richGraph()))
		m.mp.selected = "tenebrae"
		frame := ansi.Strip(m.testView())
		for i := 0; i < 8 && !strings.Contains(frame, "autonomy           wake"); i++ {
			m = keys(m, "ctrl+d")
			frame = ansi.Strip(m.testView())
		}
		if !strings.Contains(frame, "autonomy           wake") || strings.Contains(frame, "work_mode") {
			t.Fatalf("unexpected card:\n%s", frame)
		}
		if dir := os.Getenv("AGENT_NET_PROOF_DIR"); dir != "" {
			capture := fmt.Sprintf("build: %s\nstep: open and scroll Graph card at %dx%d\naction: select the project and scroll to Rules\nexpected: project card without the removed setting\nerrors: none\n\n%s\n", os.Getenv("AGENT_NET_PROOF_BUILD"), size[0], size[1], frame)
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("charter-card-%dx%d.txt", size[0], size[1])), []byte(capture), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
}
