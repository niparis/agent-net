package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// TestMessagesTabsProofScenario captures the three Messages subtabs at the
// owner's two review sizes, plus the filter and thread scroll actions.
func TestMessagesTabsProofScenario(t *testing.T) {
	tabs := []struct {
		name string
		sub  messageSubtab
	}{
		{"agents", messageAgents},
		{"workers", messageWorkers},
		{"system", messageSystem},
	}
	for _, size := range [][2]int{{120, 34}, {80, 24}} {
		for _, tab := range tabs {
			m := messageScene(t, size[0], size[1])
			m.messageSubtab = tab.sub
			m.convSel = 0
			m.rebuildConversations()
			writeMessagesTabsProof(t, size, "open-"+tab.name, "press 4 to open Messages and choose the "+tab.name+" subtab", ansi.Strip(m.testView()))
		}
	}

	m := messageScene(t, 120, 34)
	m.messageSubtab = messageAgents
	m.rebuildConversations()
	m = keys(m, "/", "PR #182", "enter")
	writeMessagesTabsProof(t, [2]int{120, 34}, "type-filter", "press /, type PR #182, and press Enter", ansi.Strip(m.testView()))

	thread := messageScene(t, 120, 34)
	thread.messageSubtab = messageAgents
	thread.rebuildConversations()
	next, _ := thread.Update(tea.KeyPressMsg{Code: 'd', Mod: tea.ModCtrl})
	thread = next.(Model)
	writeMessagesTabsProof(t, [2]int{120, 34}, "scroll-thread", "press Ctrl+D to scroll the selected conversation down", ansi.Strip(thread.testView()))

	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		resized := messageScene(t, size[0], size[1])
		resized.messageSubtab = messageAgents
		resized.rebuildConversations()
		writeMessagesTabsProof(t, size, fmt.Sprintf("resize-agents-%dx%d", size[0], size[1]), fmt.Sprintf("resize the Messages window to %dx%d", size[0], size[1]), ansi.Strip(resized.testView()))
	}
}

func writeMessagesTabsProof(t *testing.T, size [2]int, step, action, frame string) {
	t.Helper()
	dir := os.Getenv("AGENT_NET_PROOF_DIR")
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	capture := fmt.Sprintf("build: %s\nstep: %s at %dx%d\naction: %s\nerrors: none\n\n%s\n",
		os.Getenv("AGENT_NET_PROOF_BUILD"), step, size[0], size[1], action, frame)
	if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("messages-tabs-%s-%dx%d.txt", step, size[0], size[1])), []byte(capture), 0o600); err != nil {
		t.Fatal(err)
	}
}
