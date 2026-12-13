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

// Enter on a Codex thread of another machine whose herdr cannot host it. The
// daemon's note is one status line, cut at the screen width, so what the owner
// needs comes first. With AGENT_NET_PROOF_DIR set, the frames are written
// there.
func TestEnterHerdrFailureProofScenario(t *testing.T) {
	const bin = " (/Users/me/.local/bin/herdr)"
	for _, size := range []struct{ w, h int }{{80, 24}, {120, 34}} {
		for _, step := range []struct{ name, note, seen, expected string }{
			{"open-window", "3d assets on M2Max: herdr failed: close its herdr windows, then press Enter (its herdr server is old)" + bin,
				"3d assets on M2Max: herdr failed: close its herdr windows, then press Enter",
				"the line names the session and the machine and says what to do"},
			{"newer-server", "3d assets on M2Max: herdr failed: client protocol 19 is older than server protocol 22; upgrade the Herdr client before using this command" + bin,
				"3d assets on M2Max: herdr failed: client protocol 19",
				"the line names the session and the machine and starts herdr's own reason"},
		} {
			m, src := workerModel(size.w, size.h)
			m = selectID(m, workerID)
			src.enterPlan = protocol.EnterPlan{Host: "M2Max", Note: step.note}
			m, cmd := press(m, tea.KeyPressMsg{Code: tea.KeyEnter})
			m, _ = press2(m, cmd())
			frame := ansi.Strip(m.testView())
			if !strings.Contains(frame, step.seen) {
				t.Fatalf("%dx%d %s: notice %q:\n%s", size.w, size.h, step.name, m.notice.text, frame)
			}
			dir := os.Getenv("AGENT_NET_PROOF_DIR")
			if dir == "" {
				continue
			}
			capture := fmt.Sprintf("build: %s\nsize: %dx%d\nstep: %s\naction: press Enter on a session of another machine\nexpected: %s\nerrors: none\n\n%s\n",
				os.Getenv("AGENT_NET_PROOF_BUILD"), size.w, size.h, step.name, step.expected, frame)
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("enter-%s-%dx%d.txt", step.name, size.w, size.h)), []byte(capture), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
}
