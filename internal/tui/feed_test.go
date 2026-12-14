package tui

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/muesli/termenv"

	"github.com/niparis/agent-net/internal/protocol"
)

// drainSnippets runs the snippet fetches the way the program does, one at a
// time. The test helpers drop the command that Update returns, so a fetch
// marked as running is cleared first.
func drainSnippets(t *testing.T, m Model) Model {
	t.Helper()
	for i := 0; i < 100; i++ {
		for _, it := range m.feed.items {
			if it.Snip == snipLoading {
				it.Snip = snipNone
			}
		}
		cmd := m.wantSnippets()
		if cmd == nil {
			return m
		}
		m = send(m, cmd())
	}
	t.Fatal("the snippets did not settle")
	return m
}

func feedModel(events []protocol.FeedEvent, messages map[string]protocol.Message) (Model, *fakeSource) {
	src := &fakeSource{snap: fakeSnapshot(), events: events, messages: messages}
	m := New(src)
	m.loc, m.now = time.UTC, func() time.Time { return t0 }
	m = send(m, tea.WindowSizeMsg{Width: 100, Height: 30})
	m = refresh(m, src)
	return m, src
}

func TestWithdrawnMessageIsShownAsWithdrawn(t *testing.T) {
	const a, b = "s_0000000000000001", "s_0000000000000002"
	for _, size := range [][2]int{{120, 34}, {80, 24}} {
		// The thread was stored and read before the sender took the message back.
		src := &fakeSource{snap: fakeSnapshot()}
		id := messagePairID(a, b) // as the gateway keys a peer thread
		row := conversationView(id, a, b, "lead", "peer", 1, "Please review the release plan.",
			protocol.StateDispatched, t0.Add(-2*time.Minute))
		src.convFirst = protocol.ConversationPage{Conversations: []protocol.ConversationView{row}, Total: 1}
		src.convMsgs = map[string][]protocol.Message{id: {{ID: "m_withdrawn", ConversationID: "c_1", From: a, To: b,
			Type: protocol.TypeRequest, State: protocol.StateDispatched, Body: row.LastLine, CreatedAt: row.At}}}
		src.messages = map[string]protocol.Message{"m_withdrawn": src.convMsgs[id][0]}
		m := New(src)
		m.loc, m.now = time.UTC, func() time.Time { return t0 }
		m.tab, m.focus = messagesTab, focusFeed
		m = send(m, tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		m = refreshAndRun(t, m, src)
		src.events = []protocol.FeedEvent{
			ev(1, -2*time.Minute, "msg.dispatched", "m_withdrawn", a, b, "request", func(e *protocol.FeedEvent) { e.ConversationID = "c_1" }),
			ev(2, -time.Minute, "msg.withdrawn", "m_withdrawn", a, b, "request", func(e *protocol.FeedEvent) { e.ConversationID = "c_1" }),
		}
		m = refreshAndRun(t, m, src)

		view := screen(m)
		t.Logf("Messages %dx%d, open the tab after the withdrawal:\n%s", size[0], size[1], view)
		if !strings.Contains(view, "withdrawn tenebrae-53 ↔") {
			t.Errorf("%dx%d row does not say withdrawn:\n%s", size[0], size[1], view)
		}
		if !strings.Contains(view, "tenebrae-53 · withdrawn") {
			t.Errorf("%dx%d pane does not say withdrawn:\n%s", size[0], size[1], view)
		}
	}
}

func TestFeedFetchesOnlyMessagesThisMachineHasAnEndOf(t *testing.T) {
	events := []protocol.FeedEvent{
		ev(1, -2*time.Minute, "msg.stored", "m_remote", "s_0000000000000004", "s_0000000000000099", "request", nil),
		ev(2, -1*time.Minute, "msg.stored", "m_local", "s_0000000000000004", "s_0000000000000001", "request", nil),
	}
	m, src := feedModel(events, map[string]protocol.Message{
		"m_remote": {ID: "m_remote", Body: "this body belongs to two other machines"},
		"m_local":  {ID: "m_local", Body: "this one is ours"},
	})
	m.tab = messagesTab // the first lines are read on the Messages tab only
	m = drainSnippets(t, m)
	for _, id := range src.msgReqs {
		if id == "m_remote" {
			t.Fatalf("asked for the body of a message between two other machines: %v", src.msgReqs)
		}
	}
	if got := m.feed.byMsg["m_remote"].Snippet; got != "" {
		t.Fatalf("a remote body was read: %q", got)
	}
	if got := m.feed.byMsg["m_local"].Snippet; got != "this one is ours" {
		t.Fatalf("the local snippet = %q", got)
	}
}

func TestFeedFetchesEachSnippetOnce(t *testing.T) {
	m, src := feedModel(fakeEvents(), map[string]protocol.Message{
		"m_1": {ID: "m_1", Body: "hello"},
	})
	m.tab = messagesTab
	m = drainSnippets(t, m)
	first := len(src.msgReqs)
	if first == 0 {
		t.Fatal("no snippet was fetched")
	}
	m = refresh(m, src)
	m = drainSnippets(t, m)
	if len(src.msgReqs) != first {
		t.Fatalf("fetched again: %v", src.msgReqs)
	}
}

func TestFeedSnippetCleansControlCharacters(t *testing.T) {
	m, _ := feedModel(fakeEvents(), map[string]protocol.Message{
		"m_1": {ID: "m_1", Body: "line one\x1b[31m red?\x07\nsecond"},
	})
	m.tab = messagesTab
	m = drainSnippets(t, m)
	got := m.feed.byMsg["m_1"].Snippet
	if strings.ContainsRune(got, '\x1b') || strings.ContainsRune(got, '\x07') {
		t.Fatalf("control characters are still there: %q", got)
	}
	if got != "line one[31m red?" {
		t.Fatalf("snippet = %q", got)
	}
}

func TestFeedAckMarksItsParentAcknowledged(t *testing.T) {
	f := &feed{byMsg: map[string]*feedItem{}}
	f.applyMessage(ev(1, -2*time.Minute, "msg.stored", "m_1", "s_a", "s_b", "request", nil))
	f.applyMessage(ev(2, -time.Minute, "msg.stored", "m_2", "s_b", "s_a", "ack", func(e *protocol.FeedEvent) { e.Parent = "m_1" }))
	if got := f.byMsg["m_1"].State; got != protocol.StateAcknowledged {
		t.Fatalf("parent state = %q, want %q", got, protocol.StateAcknowledged)
	}
	// A plain reply still marks its parent replied.
	f.applyMessage(ev(3, -time.Minute, "msg.stored", "m_3", "s_b", "s_a", "reply", func(e *protocol.FeedEvent) { e.Parent = "m_2" }))
	if got := f.byMsg["m_2"].State; got != protocol.StateReplied {
		t.Fatalf("reply parent state = %q, want %q", got, protocol.StateReplied)
	}
}

func TestFeedEndSelectsTheLatestMessageInTheThread(t *testing.T) {
	m, _ := feedModel(fakeEvents(), nil)
	m = keys(m, "4")
	m = selectFeedMessage(m, "m_1")
	next, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyEnd})
	m = next.(Model)
	if m.open != nil {
		t.Fatalf("end opened another view: body=%+v", m.open)
	}
	if it := m.selectedConversationItem(); it == nil || it.MsgID != "m_2" {
		t.Fatalf("end did not select the latest thread message: %+v", it)
	}
}

func TestFeedEnterOpensTheMessageBody(t *testing.T) {
	m, _ := feedModel(fakeEvents(), nil)
	m = keys(m, "4")
	m = selectFeedMessage(m, "m_1")
	next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m = next.(Model)
	if m.open == nil || m.open.id != "m_1" || cmd == nil {
		t.Fatalf("enter did not open the body: %+v", m.open)
	}
}

func TestGoldenFeedSnippets(t *testing.T) {
	src := &fakeSource{snap: fakeSnapshot(), events: fakeEvents(), messages: map[string]protocol.Message{
		"m_1": {ID: "m_1", Body: "Deploy done, digest sha256:9f2c1a7b\nrun the smoke test when you can"},
		"m_2": {ID: "m_2", Body: "Checked on build-vm, all green."},
		"m_3": {ID: "m_3", Body: "Which model do you run for the risk model?"},
		"m_4": {ID: "m_4", Body: "Heads up: the nightly job moved to 03:00."},
		"m_5": {ID: "m_5", Body: "Can you review tenebrae-nexus/truenas-stacks #817?"},
	}}
	src.usage, src.counts, src.tops = fakeUsage(), fakeCounts(), fakeTops()
	m := New(src)
	m.loc, m.now = time.UTC, func() time.Time { return t0 }
	m = send(m, tea.WindowSizeMsg{Width: 120, Height: 34})
	m = settle(refresh(m, src))
	m = drainSnippets(t, m)
	golden(t, "view_120x34_feed_snippets", quietFixtures(m).testView())
}

func TestHelpListsTheMessageStates(t *testing.T) {
	m := keys(newModel(120, 40), "4", "?")
	out := strings.Join(m.helpContent(120), "\n")
	for _, want := range []string{"pending", "delivered", "replied", "failed", "...", "✓", "↩", "✗"} {
		if !strings.Contains(out, want) {
			t.Errorf("the help lacks %q", want)
		}
	}
}

func TestMessagesPanelAndCTOColors(t *testing.T) {
	m := keys(newModel(120, 34), "4")
	it := m.feed.items[m.feedCur]
	it.FromCTO = true
	old := testColorProfile
	defer setTestColorProfile(old)
	setTestColorProfile(termenv.TrueColor)
	v := m.testView()
	for _, want := range []string{"Messages", "▸", "CTO", "48;2;34;48;58"} {
		if !strings.Contains(v, want) {
			t.Errorf("missing %q", want)
		}
	}
	if !strings.Contains(v, lipgloss.NewStyle().Foreground(roleCTO).Render("CTO")[:7]) {
		t.Error("CTO sender is not purple")
	}
}

func TestOlderFeedDetectsCTOSender(t *testing.T) {
	f := newFeed()
	f.apply([]protocol.FeedEvent{{Event: protocol.Event{ID: 1, Kind: "msg.stored", MessageID: "m_cto", Detail: "type=request by=cto"}}})
	if f.byMsg["m_cto"] == nil || !f.byMsg["m_cto"].FromCTO {
		t.Fatal("CTO sender lost from older feed")
	}
}

// selectFeedMessage marks one message and the row that holds it, the way the
// keys do.
func selectFeedMessage(m Model, id string) Model {
	for i, it := range m.feed.items {
		if it.MsgID != id {
			continue
		}
		m.feedCur = i
		for j, r := range m.messageConversations() {
			for _, idx := range r.items {
				if idx == i {
					m.convSel = j
				}
			}
		}
		return m
	}
	return m
}

func TestMessagesOwnerInstruction(t *testing.T) {
	m := keys(newModel(120, 34), "4")
	it := m.feed.items[m.feedCur]
	m.applySnippet(snippetMsg{id: it.MsgID, msg: protocol.Message{Body: "work", OwnerInstruction: "ask the agent"}})
	v := m.testView()
	if !strings.Contains(v, "you→") || !strings.Contains(v, "ask the agent") {
		t.Fatal(v)
	}
	golden(t, "messages_owner_instruction_120x34", m.testView())
}
