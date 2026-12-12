package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/niparis/agent-net/internal/protocol"
)

// The integrations form at the two proof sizes: open it, then move to the last
// row. AGENT_NET_WRITE_FRAMES names a folder that gets the frames as text.
func TestIntegrationsFormScene(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		t.Run(fmt.Sprintf("%dx%d", size[0], size[1]), func(t *testing.T) {
			m, src := workerModel(size[0], size[1])
			src.intg, src.intgSet = protocol.Integrations{PolicyHook: true}, true
			capture := func(step string) {
				frame := ansi.Strip(m.testView())
				if strings.Contains(frame, "hint which session") || !strings.Contains(frame, "Keep harnesses updated") {
					t.Errorf("%s:\n%s", step, frame)
				}
				if dir := os.Getenv("AGENT_NET_WRITE_FRAMES"); dir != "" {
					name := fmt.Sprintf("integrations-%s-%dx%d.txt", step, size[0], size[1])
					if err := os.WriteFile(filepath.Join(dir, name), []byte(frame+"\n"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}
			m, cmd := openSessionSetting(m, 2)
			m = send(m, cmd())
			capture("open")
			for range protocol.IntegrationSpecs() {
				m, _ = press(m, tea.KeyPressMsg{Code: tea.KeyDown})
			}
			capture("last-row")
		})
	}
}
