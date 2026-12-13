package tui

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/niparis/agent-net/internal/protocol"
)

// TestCTOStartBlockProofScenario renders the CTO box before and after the
// daemon hides the start block in a timeline read. Before, the first owner
// message shows the charter and notes in front of the owner's words. After, it
// shows only what he typed. Frames at 80x24 and 120x34 go to
// AGENT_NET_PROOF_DIR when it is set (scripts/cto-start-block-proof.sh).
func TestCTOStartBlockProofScenario(t *testing.T) {
	const owner = "please check the release"
	block := protocol.AgentCharterHeading + "\npurpose: run the network\nrules: plain English\n" +
		protocol.NotesIndexHeading + "1): deploy-order. Read one with agent_notes_find; save one with agent_note_write."
	before := block + "\n\n" + owner
	after := protocol.StripStartBlock(before)
	if after != owner {
		t.Fatalf("the strip left %q, want %q", after, owner)
	}
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		for _, step := range []struct {
			name   string
			text   string
			target string
			want   bool
		}{
			{"before", before, protocol.AgentCharterHeading, true},
			{"after", after, "you: " + owner, false},
		} {
			src := &fakeCTOSource{
				fakeSource: &fakeSource{snap: fakeSnapshot()},
				events: protocol.CTOEvents{Messages: []json.RawMessage{
					messageJSON(t, "user", step.text, 1000),
					messageJSON(t, "assistant", "on it", 2000),
				}},
			}
			m := New(src)
			m.snap = fakeSnapshot()
			m.width, m.height = size[0], size[1]
			updated, _ := m.update(tea.KeyPressMsg{Text: "C", Code: []rune("C")[0]})
			m = updated.(Model)
			updated, _ = m.update(m.ctoPollCmd()())
			m = updated.(Model)
			frame := ""
			for scroll := 0; scroll <= 20 && !strings.Contains(frame, step.target); scroll++ {
				frame = ansi.Strip(m.testView())
				if strings.Contains(frame, step.target) {
					break
				}
				next, _ := m.ctoKey(tea.KeyPressMsg{Code: tea.KeyPgUp})
				m = next.(Model)
			}
			seesBlock := strings.Contains(frame, protocol.AgentCharterHeading)
			if !strings.Contains(frame, step.target) || seesBlock != step.want {
				t.Fatalf("%dx%d %s: block shown %t, want %t, target %q missing:\n%s", size[0], size[1], step.name, seesBlock, step.want, step.target, frame)
			}
			writeCTOStartBlockFrame(t, size, step.name, step.want, frame)
		}
	}
}

func messageJSON(t *testing.T, kind, text string, at int64) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(map[string]any{"type": kind, "text": text, "time": map[string]int64{"created": at}})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func writeCTOStartBlockFrame(t *testing.T, size [2]int, step string, block bool, frame string) {
	t.Helper()
	dir := os.Getenv("AGENT_NET_PROOF_DIR")
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	expected := "the owner's own words, without the start block"
	if block {
		expected = "the start block in front of the owner's own words"
	}
	capture := fmt.Sprintf("build: %s\nstep: %s in the CTO box at %dx%d\naction: open the CTO and wait for the timeline read\nexpected: %s\nerrors: none\n\n%s\n",
		os.Getenv("AGENT_NET_PROOF_BUILD"), step, size[0], size[1], expected, frame)
	if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("cto-start-block-%s-%dx%d.txt", step, size[0], size[1])), []byte(capture), 0o600); err != nil {
		t.Fatal(err)
	}
}
