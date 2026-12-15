package tui

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/niparis/agent-net/internal/protocol"
)

// A cached graph from an older gateway must not restore the duplicate rule store.
func TestProjectRulesRemovedProofScenario(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		var v protocol.GraphView
		if err := json.Unmarshal([]byte(`{"nodes":[{"name":"shop","kind":"component","bar":[{"id":"B1","text":"Duplicate stored rule."}]}]}`), &v); err != nil {
			t.Fatal(err)
		}
		m := openMap(t, mapModel(size[0], size[1], v))
		m.mp.selected = "shop"
		frame := ansi.Strip(m.testView())
		if !strings.Contains(frame, "shop") || strings.Contains(frame, "Duplicate stored rule.") || strings.Contains(frame, "Project rules") {
			t.Fatalf("card:\n%s", frame)
		}
		if dir := os.Getenv("AGENT_NET_PROOF_DIR"); dir != "" {
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			capture := fmt.Sprintf("build: %s\nstep: open project card at %dx%d\naction: open graph, select shop\nlocale: C; font: terminal cells; data: fixed legacy graph\nerrors: none\n\n%s\n", os.Getenv("AGENT_NET_PROOF_BUILD"), size[0], size[1], frame)
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("project-rules-removed-%dx%d.txt", size[0], size[1])), []byte(capture), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
}
