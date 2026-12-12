package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/niparis/agent-net/internal/protocol"
)

// TestVisualProofScenario renders independent fixed-data scenes. The shell
// scenario exports captures using the same renderer as the TUI screen tests.
func TestVisualProofScenario(t *testing.T) {
	for _, size := range []struct{ w, h int }{{120, 34}, {80, 24}} {
		m := newModel(size.w, size.h)
		m.tab = quotasTab
		m.qualityDetail = true
		m.showWeekly = true
		m.weeklyLoaded = true
		m.weeklyScores = []protocol.ScoresWeeklyRow{{Week: "2026-W46", Runs: 2}}
		frame := ansi.Strip(m.testView())
		if !strings.Contains(frame, "2026-W46") {
			t.Fatal(frame)
		}
		if strings.Contains(frame, "proof unavailable") {
			t.Fatalf("the removed proof-unavailable line is still shown:\n%s", frame)
		}
		if dir := os.Getenv("AGENT_NET_PROOF_DIR"); dir != "" {
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			capture := fmt.Sprintf("build: %s\nstep: open weekly quality at %dx%d\naction: open Quality, scores over time\nexpected: the weekly table, no proof-unavailable line\nerrors: none\n\n%s\n", os.Getenv("AGENT_NET_PROOF_BUILD"), size.w, size.h, frame)
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("weekly-%dx%d.txt", size.w, size.h)), []byte(capture), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
}
