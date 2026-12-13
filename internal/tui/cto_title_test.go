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

// titledCTO is the Sessions screen after the daemon has named the CTO Atlas.
func titledCTO(t *testing.T) (Model, *ctoNameFake) {
	t.Helper()
	src := &ctoNameFake{fakeSource: &fakeSource{snap: fakeSnapshot()}, title: "Atlas"}
	m := New(src)
	m.loc, m.now = time.UTC, func() time.Time { return t0 }
	m = send(m, tea.WindowSizeMsg{Width: 120, Height: 34})
	m = refresh(m, src)
	cmd := m.ctoNameTick()
	m = send(m, cmd())
	return m, src
}

func TestCTOTitleOnOwnerScreens(t *testing.T) {
	m, _ := titledCTO(t)
	if got := m.ctoTitle(); got != "Atlas" {
		t.Fatalf("ctoTitle() = %q, want Atlas", got)
	}
	m.tab, m.focus, m.mapOn = messagesTab, focusFeed, false
	m.feed = newFeed()
	m.feed.apply([]protocol.FeedEvent{{
		Event:          protocol.Event{ID: 1, Time: t0.Add(-time.Minute), Kind: "msg.stored", MessageID: "m_cto"},
		From:           "s_0000000000000002",
		To:             "s_0000000000000001",
		Type:           "notification",
		FromCTO:        true,
		ConversationID: "c_cto",
	}})
	m.feed.byMsg["m_cto"].Snippet = "Please check the deployment."
	rows := m.messageConversations()
	if len(rows) != 1 {
		t.Fatalf("conversations = %+v", rows)
	}
	chat := ansi.Strip(strings.Join(m.conversationChat(rows[0], 80), "\n"))
	if !strings.Contains(chat, "Atlas") || strings.Contains(chat, "CTO") {
		t.Errorf("Messages sender is not the owner's title:\n%s", chat)
	}
	line := ansi.Strip(m.messageConversationText(rows[0], 100, false))
	if !strings.Contains(line, "Atlas ↔") || strings.Contains(line, "CTO ↔") {
		t.Errorf("conversation row is not the owner's title: %s", line)
	}

	m.helpAll = true
	help := strings.Join(strings.Fields(ansi.Strip(strings.Join(m.helpContent(120), "\n"))), " ")
	for _, want := range []string{"open the Atlas session"} {
		if !strings.Contains(help, want) {
			t.Errorf("help lacks %q:\n%s", want, help)
		}
	}
	if strings.Contains(help, "CTO") {
		t.Errorf("help still says CTO:\n%s", help)
	}

	m.focus = focusSessions
	if line := ansi.Strip(m.helpLine(120)); !strings.Contains(line, "c Atlas") {
		t.Errorf("Sessions key line: %s", line)
	}
}

func TestCTOTitleGoldens(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		m, _ := titledCTO(t)
		m.width, m.height = size[0], size[1]

		m.helpAll = true
		help := strings.Join(m.helpContent(size[0]), "\n")
		golden(t, fmt.Sprintf("cto_title_help_%dx", size[0]), help)

		m.tab, m.focus, m.mapOn = messagesTab, focusFeed, false
		m.feed = newFeed()
		m.feed.apply([]protocol.FeedEvent{{
			Event:          protocol.Event{ID: 1, Time: t0.Add(-time.Minute), Kind: "msg.stored", MessageID: "m_cto"},
			From:           "s_0000000000000002",
			To:             "s_0000000000000001",
			Type:           "notification",
			FromCTO:        true,
			ConversationID: "c_cto",
		}})
		m.feed.byMsg["m_cto"].Snippet = "Please check the deployment."
		m.feedCur = 0
		src := m.src.(*ctoNameFake)
		src.messages = map[string]protocol.Message{"m_cto": {ID: "m_cto", ConversationID: "c_cto", Body: "Please check the deployment.\nIt is on staging."}}
		m = drainSnippets(t, m)
		golden(t, fmt.Sprintf("cto_title_messages_%dx%d", size[0], size[1]), m.testView())
	}
}
