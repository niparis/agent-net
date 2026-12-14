package tui

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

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
