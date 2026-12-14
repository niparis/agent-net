package tui

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/niparis/agent-net/internal/protocol"
)

func TestRetiredPromptScenes(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		for _, step := range []string{"open", "scroll", "resize"} {
			t.Run(fmt.Sprintf("%s_%dx%d", step, size[0], size[1]), func(t *testing.T) {
				width, height := size[0], size[1]
				if step == "resize" {
					width, height = width+20, height+4
				}
				m := keys(newModel(width, height), "4")
				it := m.feed.items[m.feedCur]
				var msg protocol.Message
				if err := json.Unmarshal([]byte(`{"body":"Review the change and report the result.","owner_instruction":"retired stamp"}`), &msg); err != nil {
					t.Fatal(err)
				}
				m.applySnippet(snippetMsg{id: it.MsgID, msg: msg})
				switch step {
				case "scroll":
					m = keys(m, "j")
				case "resize":
					m = send(m, tea.WindowSizeMsg{Width: size[0], Height: size[1]})
				}
				frame := m.testView()
				if strings.Contains(frame, "retired stamp") || strings.Contains(frame, "Your instruction:") {
					t.Fatal(frame)
				}
				golden(t, fmt.Sprintf("retired_prompt_%s_%dx%d", step, size[0], size[1]), frame)
			})
		}
	}
}

func TestRetiredWorkerNoteScenes(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		t.Run(fmt.Sprintf("open_%dx%d", size[0], size[1]), func(t *testing.T) {
			snap := fakeSnapshot()
			snap.Agents = snap.Agents[:1]
			profile := snap.Agents[0].Profile
			if err := json.Unmarshal([]byte(`{"task":"Review worker s_0123456789abcdef","task_note":"(worker s_0123456789abcdef ended Nov 9 01:07 UTC)"}`), &profile); err != nil {
				t.Fatal(err)
			}
			snap.Agents[0].Profile = profile
			src := &fakeSource{snap: snap}
			m := New(src)
			m.now = func() time.Time { return t0 }
			m.loc = time.UTC
			m = send(m, tea.WindowSizeMsg{Width: size[0], Height: size[1]})
			m = settle(refresh(m, src))
			if got := taskText(snap.Agents[0]); got != profile.Task {
				t.Fatalf("task: %s", got)
			}
			frame := m.testView()
			if strings.Contains(frame, "ended Nov 9") {
				t.Fatal(frame)
			}
			golden(t, fmt.Sprintf("retired_worker_note_open_%dx%d", size[0], size[1]), frame)
		})
	}
}
