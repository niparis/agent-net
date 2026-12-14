package tui

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/niparis/agent-net/internal/protocol"
)

// The scenario reads messages produced by the daemon and gateway fixtures,
// then uses the same renderer and key handler as the owner's Messages view.
func TestWorkerNoticesProofScenario(t *testing.T) {
	dir := os.Getenv("AGENT_NET_PROOF_DIR")
	if dir == "" {
		t.Skip("run scripts/verify-batch-citations.sh for message fixtures")
	}
	for _, name := range []string{"worker-start", "worker-handback", "worker-batch"} {
		if only := os.Getenv("AGENT_NET_PROOF_MESSAGE"); only != "" && name != only {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, name+".json"))
		if err != nil {
			t.Fatal(err)
		}
		var msg protocol.Message
		if err := json.Unmarshal(raw, &msg); err != nil {
			t.Fatal(err)
		}
		msg.ID = "m_fixture"
		msg.ConversationID = "c_fixture"
		msg.CreatedAt = t0
		for _, size := range [][2]int{{80, 24}, {120, 34}} {
			for _, step := range []string{"open", "scroll"} {
				if step == "scroll" && name == "worker-start" {
					continue
				}
				m := newModel(size[0], size[1])
				m.loc = time.UTC
				m.now = func() time.Time { return t0 }
				m.tab = messagesTab
				m.open = &openMsg{id: msg.ID, msg: msg}
				frame := ansi.Strip(m.testView())
				action := "open Messages and select the " + name + " message"
				expected := "one worker notice header and the message's first fields"
				required := "status: "
				if name == "worker-batch" {
					required = "messages arrived"
					expected = "both held messages appear in one batch"
				}
				if step == "scroll" {
					action = "open the hand-back, then press PgDown until the worker report is visible"
					expected = "the worker report and complete: yes follow the accept contract"
					target := "complete: yes"
					if name == "worker-batch" {
						target = "external context"
						action = "open the batch, then press PgDown until its external citation is visible"
						expected = "each held body appears once; only the external citation gets a note"
					}
					for !strings.Contains(frame, target) {
						previous := m.open.scroll
						m, _ = press(m, tea.KeyPressMsg{Code: tea.KeyPgDown})
						frame = ansi.Strip(m.testView())
						if m.open.scroll == previous || m.open.scroll > len(msg.Body) {
							t.Fatalf("report did not become visible:\n%s", frame)
						}
					}
				} else if !strings.Contains(frame, required) {
					t.Fatalf("notice fields missing:\n%s", frame)
				}
				writeProofFrame(t, name, size[0], size[1], step, action, expected, frame)
			}
		}
	}
}
