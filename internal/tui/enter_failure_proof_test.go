package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/testpty"
)

func TestEnterFailureProofScenario(t *testing.T) {
	testpty.Skip(t)
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		w, h := size[0], size[1]
		t.Run(fmt.Sprintf("%dx%d", w, h), func(t *testing.T) {
			m, src := workerModel(w, h)
			m = selectID(m, workerID)
			src.enterPlan = protocol.EnterPlan{Argv: []string{"sh", "-c", "printf 'error: terminal already has an attached client\\n' >&2; exit 1"}, Note: "Press ctrl+] to come back here; tenebrae (Mac) keeps running."}
			m.execProcess = runProxy
			m, cmd := pressE(m)
			m, cmd = press2(m, cmd())
			if cmd == nil {
				t.Fatal("missing enter command")
			}
			m, _ = press2(m, cmd())
			if !strings.Contains(m.notice.text, "error: terminal already has an attached client (exit status 1)") {
				t.Fatalf("notice: %s", m.notice.text)
			}
			frame := ansi.Strip(m.testView())
			capture := fmt.Sprintf("build: %s\nstep: open session at %dx%d\naction: select tenebrae and press Enter; the attach command exits with status 1\nerrors: error: terminal already has an attached client (exit status 1)\n\n%s\n", os.Getenv("AGENT_NET_PROOF_BUILD"), w, h, frame)
			if dir := os.Getenv("AGENT_NET_PROOF_DIR"); dir != "" {
				if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("enter-failure-%dx%d.txt", w, h)), []byte(capture), 0600); err != nil {
					t.Fatal(err)
				}
			}
			t.Logf("%s", capture)
		})
	}
}
