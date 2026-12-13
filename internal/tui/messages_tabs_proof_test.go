package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/niparis/agent-net/internal/protocol"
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

// TestMessagesMisfiledNoticeProofScenario is the v0.5.307 defect: a worker
// brief named the reserved sender, and the agent-net notice that joined it
// topped the Workers subtab. The frames show Workers empty and the notice in
// System, at the owner's two review sizes.
func TestMessagesMisfiledNoticeProofScenario(t *testing.T) {
	const lead = "s_lead_fixture"
	for _, size := range [][2]int{{120, 34}, {80, 24}} {
		m := newModel(size[0], size[1])
		m.tab, m.focus = messagesTab, focusFeed
		m.snap.Agents = append(m.snap.Agents, agent(lead, "n_mac", "Mac", "claude", "tenebrae - lead", nil))
		threadFeed(&m,
			ev(1, -3*time.Minute, "msg.stored", "brief", lead, "agent-net", protocol.TypeRequest, func(e *protocol.FeedEvent) {
				e.ConversationID = "c_closing"
			}),
			ev(2, -time.Minute, "msg.stored", "closing", "agent-net", lead, protocol.TypeNotification, func(e *protocol.FeedEvent) {
				e.ConversationID = "c_closing"
			}),
		)
		m.feed.byMsg["brief"].Body = "[agent-net worker brief]\n\nTask:\nclosing: self-loop, blocked"
		m.feed.byMsg["brief"].Snippet = "closing: self-loop, blocked"
		m.feed.byMsg["closing"].Snippet = "closing: self-loop, blocked"

		m.messageSubtab = messageWorkers
		writeMessagesTabsProof(t, size, "notice-workers", "open Messages and choose Workers after a worker brief named agent-net", ansi.Strip(m.testView()))
		m.messageSubtab = messageSystem
		writeMessagesTabsProof(t, size, "notice-system", "choose System: the agent-net notice to the lead is here", ansi.Strip(m.testView()))
	}
}

// TestMessagesStoredReservedThreadProofScenario is the v0.5.313 defect as the
// owner saw it: the gateway's stored row for a worker run whose session is the
// reserved sender. The frames show Workers without it and System with it, at
// the owner's two review sizes.
func TestMessagesStoredReservedThreadProofScenario(t *testing.T) {
	const lead = "s_lead_fixture"
	for _, size := range [][2]int{{120, 34}, {80, 24}} {
		m := newModel(size[0], size[1])
		m.tab, m.focus = messagesTab, focusFeed
		threadFeed(&m)
		m.snap.Agents = append(m.snap.Agents, agent(lead, "n_mac", "Mac", "claude", "tenebrae - lead", nil))
		m.storedConvs = []protocol.ConversationView{reservedWorkerRow(lead)}
		m.convLoaded = true

		m.messageSubtab = messageWorkers
		m.rebuildConversations()
		writeMessagesTabsProof(t, size, "stored-workers", "open Messages and choose Workers: the stored agent-net worker row should not be here", ansi.Strip(m.testView()))
		m.messageSubtab = messageSystem
		m.rebuildConversations()
		writeMessagesTabsProof(t, size, "stored-system", "choose System: the stored row with agent-net at one end is here, named for the lead", ansi.Strip(m.testView()))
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
