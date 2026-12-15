package tui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/niparis/agent-net/internal/protocol"
)

func TestWorkerDiffProofScenario(t *testing.T) {
	for _, step := range []struct{ name, action, worktree, review, note, want string }{
		{"remote", "open the remote worker notice and scroll to the checklist", "/work/demo", "the attached diff.patch", "", "attached diff.patch"},
		{"fallback", "open a remote notice whose patch was too large and scroll to the checklist", "/work/demo", "the diff on origin branch agent-net/w_demo", "diff.patch was not attached because the diff is too large; see origin branch agent-net/w_demo", "origin branch agent-net/w_demo"},
		{"local", "open the local worker notice and scroll to the checklist", "/work/demo", "", "", "/work/demo"},
		{"no-branch", "open a remote notice without an available branch", "/work/demo", "the changes in the project folder", "diff.patch was not attached because the diff base is unavailable; no branch is available", "no branch is available"},
		{"no-worktree", "open a remote notice without a worktree", "", "", "", "the changes in the project folder"},
	} {
		for _, size := range [][2]int{{80, 24}, {120, 34}} {
			t.Run(fmt.Sprintf("%s-%dx%d", step.name, size[0], size[1]), func(t *testing.T) {
				branch := "agent-net/w_demo"
				if step.name == "no-branch" || step.name == "no-worktree" {
					branch = ""
				}
				n := protocol.WorkerNotice{Status: "done", Session: "s_worker", Harness: "fake", Project: "demo", Host: "worker", Worktree: step.worktree, Branch: branch, ReviewDiff: step.review, Note: step.note}
				body := protocol.FormatWorkerNotice(n, "done")
				msg := protocol.Message{ID: "m_notice", Body: body, ConversationID: "c_demo", CreatedAt: t0}
				src := &fakeSource{snap: fakeSnapshot(), messages: map[string]protocol.Message{msg.ID: msg}}
				m := New(src)
				m.loc, m.now = time.UTC, func() time.Time { return t0 }
				m = send(m, tea.WindowSizeMsg{Width: size[0], Height: size[1]})
				m = refresh(m, src)
				m.tab = messagesTab
				m.open = &openMsg{id: msg.ID, msg: msg, scroll: 1000}
				frame := ansi.Strip(strings.Join(m.messageView(size[0], size[1]), "\n"))
				if !strings.Contains(strings.Join(strings.Fields(frame), " "), step.want) {
					t.Fatalf("missing %q:\n%s", step.want, frame)
				}
				if step.name == "no-branch" && strings.Contains(frame, "(branch )") {
					t.Fatalf("empty branch shown:\n%s", frame)
				}
				for _, line := range strings.Split(frame, "\n") {
					if ansi.StringWidth(line) > size[0] {
						t.Fatalf("line overflow: %q", line)
					}
				}
				t.Logf("step: %s; action: %s; frame %dx%d:\n%s", step.name, step.action, size[0], size[1], frame)
				writeProofFrame(t, "worker-diff", size[0], size[1], step.name, step.action, step.want, frame)
			})
		}
	}
}
