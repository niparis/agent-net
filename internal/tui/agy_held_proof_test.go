package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/niparis/agent-net/internal/protocol"
)

// A message an idle agy session does not take says why in its body, at both
// screen sizes. The details are the daemon's (internal/daemon agy_hold_test.go).
// With AGENT_NET_PROOF_DIR set, the frames are written there
// (scripts/agy-held-proof.sh).
func TestAgyHeldProofScenario(t *testing.T) {
	sent := protocol.Message{ID: "m_wait", Body: "please review the change", ConversationID: "c_review", CreatedAt: t0.Add(-2 * time.Minute)}
	messages := map[string]protocol.Message{sent.ID: sent}
	for _, step := range []struct{ file, action, detail string }{
		{"1-draft", "send a message to an idle agy session while its input box holds a draft", "waiting: the input box shows a draft"},
		{"2-no-box", "the same, with work in the background and no input box on the screen", "waiting: no input box on the screen"},
		{"3-typed", "the input box is empty again", "typed into herdr; waiting for the turn to start"},
	} {
		events := []protocol.FeedEvent{ev(1, -2*time.Minute, "msg.dispatched", "m_wait", "s_0000000000000002", "s_0000000000000001", "request", func(e *protocol.FeedEvent) {
			e.Detail = step.detail
		})}
		for _, size := range [][2]int{{80, 24}, {120, 34}} {
			w, h := size[0], size[1]
			src := &fakeSource{snap: fakeSnapshot(), events: events, messages: messages}
			m := New(src)
			m.loc, m.now = time.UTC, func() time.Time { return t0 }
			m = send(m, tea.WindowSizeMsg{Width: w, Height: h})
			m = refresh(m, src)
			m.tab = messagesTab
			m.feedCur = m.feedLastVisible()
			m.open = &openMsg{id: sent.ID, msg: sent}
			frame := ansi.Strip(strings.Join(m.messageView(w, 8), "\n"))
			if !strings.Contains(frame, step.detail) {
				t.Fatalf("%dx%d: %q missing:\n%s", w, h, step.detail, frame)
			}
			for _, line := range strings.Split(frame, "\n") {
				if ansi.StringWidth(line) > w {
					t.Fatalf("%dx%d: line overflow: %q", w, h, line)
				}
			}
			dir := os.Getenv("AGENT_NET_PROOF_DIR")
			if dir == "" {
				continue
			}
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			capture := fmt.Sprintf("build: %s\nstep: open the message in the Messages tab at %dx%d\naction: %s\nexpected: the body says %q\nerrors: none\n\n%s\n",
				os.Getenv("AGENT_NET_PROOF_BUILD"), w, h, step.action, step.detail, frame)
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("agy-held-%s-%dx%d.txt", step.file, w, h)), []byte(capture), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
}
