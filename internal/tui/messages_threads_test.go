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

// threadHistoryRows makes count stored threads, newest first, spread over 30
// days. The two fixture sessions are the pair of every thread.
func threadHistoryRows(count int) []protocol.ConversationView {
	const a, b = "s_0000000000000001", "s_0000000000000002"
	rows := make([]protocol.ConversationView, 0, count)
	for i := 0; i < count; i++ {
		at := t0.Add(-time.Duration(i) * 30 * 24 * time.Hour / time.Duration(count))
		state := protocol.StateReplied
		typ := protocol.TypeReply
		if i%4 == 1 {
			state, typ = protocol.StateStored, protocol.TypeRequest
		}
		row := conversationView(fmt.Sprintf("c_%03d", i), a, b, "tenebrae-53", "strategies",
			i%5+1, fmt.Sprintf("Thread %03d: the last line of the conversation", i), state, at)
		row.Type = typ
		rows = append(rows, row)
	}
	return rows
}

// pageThreads answers the list in pages of the size the screen asks for, with
// a version, the way the gateway does.
func pageThreads(src *fakeSource, rows []protocol.ConversationView) {
	src.convVersion = 7
	page := func(start, end int, next string) protocol.ConversationPage {
		return protocol.ConversationPage{Conversations: rows[start:end], Total: len(rows), Next: next}
	}
	end := min(conversationPageSize, len(rows))
	src.convFirst = page(0, end, "")
	src.convMore = map[string]protocol.ConversationPage{}
	if end < len(rows) {
		src.convFirst.Next = fmt.Sprint(end)
	}
	for start := end; start < len(rows); start += conversationPageSize {
		stop := min(start+conversationPageSize, len(rows))
		next := ""
		if stop < len(rows) {
			next = fmt.Sprint(stop)
		}
		src.convMore[fmt.Sprint(start)] = page(start, stop, next)
	}
}

func loadAllConversationPages(t *testing.T, m Model) Model {
	t.Helper()
	for m.convNext != "" {
		if len(m.convs) == 0 {
			t.Fatal("conversation page has no rows to reach")
		}
		m.convSel = len(m.convs) - 1
		next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
		m = runCommands(t, next.(Model), cmd)
	}
	return m
}

func TestConversationPaginationFrames(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		t.Run(fmt.Sprintf("%dx%d", size[0], size[1]), func(t *testing.T) {
			src := &fakeSource{snap: fakeSnapshot()}
			pageThreads(src, threadHistoryRows(800))
			m := New(src)
			m.loc, m.now = time.UTC, func() time.Time { return t0 }
			m.tab, m.focus = messagesTab, focusFeed
			m = send(m, tea.WindowSizeMsg{Width: size[0], Height: size[1]})
			m = refreshAndRun(t, m, src)
			if len(src.convCalls) != 1 {
				t.Fatalf("open made %d conversation queries, want one", len(src.convCalls))
			}
			t.Logf("step open Messages; action: show the visible page; frame:\n%s", m.testView())

			m.convSel = len(m.convs) - 1
			next, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
			m = runCommands(t, next.(Model), cmd)
			if len(src.convCalls) != 2 || len(m.messageConversations()) != 800 {
				t.Fatalf("scroll made %d conversation queries and loaded %d rows, want 2 and 800", len(src.convCalls), len(m.messageConversations()))
			}
			t.Logf("step scroll to page end; action: press down at the last loaded row; frame:\n%s", m.testView())
		})
	}
}

func TestMessageListLoadsEveryStoredThread(t *testing.T) {
	src := &fakeSource{snap: fakeSnapshot()}
	pageThreads(src, threadHistoryRows(500))
	m := New(src)
	m.loc, m.now = time.UTC, func() time.Time { return t0 }
	m.tab, m.focus = messagesTab, focusFeed
	m = send(m, tea.WindowSizeMsg{Width: 120, Height: 34})
	m = refreshAndRun(t, m, src)

	rows := m.messageConversations()
	if len(rows) != conversationPageSize {
		t.Fatalf("the list has %d threads, want the visible page of %d", len(rows), conversationPageSize)
	}
	if got := rows[len(rows)-1].lastLine; got != "Thread 399: the last line of the conversation" {
		t.Fatalf("the last thread on the visible page is %q", got)
	}
	view := ansi.Strip(strings.Join(m.messagesView(120, 34), "\n"))
	if !strings.Contains(view, "500 threads") {
		t.Fatalf("the footer does not retain the known total:\n%s", view)
	}
	if got := len(src.convCalls); got != 1 {
		t.Fatalf("the initial load made %d conversations calls, want one visible page", got)
	}
	golden(t, "messages_all_threads_120x34", m.testView())

	// Reaching each end asks for its next page without preloading it on reconnect.
	m = loadAllConversationPages(t, m)
	rows = m.messageConversations()
	if len(rows) != 500 {
		t.Fatalf("the list has %d threads after reaching its end, want all 500", len(rows))
	}
	m.convSel = len(rows) - 1
	if got := m.selectedConversationIndex(m.messageConversations()); got != len(rows)-1 {
		t.Fatalf("the list did not reach its last row after loading: %d", got)
	}
	view = ansi.Strip(strings.Join(m.messagesView(120, 34), "\n"))
	ageText := threadAge(t0.Sub(rows[len(rows)-1].at), true)
	if !strings.Contains(view, ageText) {
		t.Fatalf("the oldest thread (%s) is not on screen:\n%s", ageText, view)
	}
	golden(t, "messages_all_threads_oldest_120x34", m.testView())
}

func TestFilteredMessageListLoadsOlderPages(t *testing.T) {
	for _, size := range [][2]int{{80, 24}, {120, 34}} {
		t.Run(fmt.Sprintf("%dx%d", size[0], size[1]), func(t *testing.T) {
			src := &fakeSource{snap: fakeSnapshot()}
			rows := threadHistoryRows(800)
			rows[450].LastLine = "page-two-only"
			pageThreads(src, rows)
			m := New(src)
			m.loc, m.now = time.UTC, func() time.Time { return t0 }
			m.tab, m.focus = messagesTab, focusFeed
			m = send(m, tea.WindowSizeMsg{Width: size[0], Height: size[1]})
			m = refreshAndRun(t, m, src)
			if len(src.convCalls) != 1 {
				t.Fatalf("open made %d conversation queries, want one", len(src.convCalls))
			}
			t.Logf("step open Messages; action: show the visible page; frame:\n%s", m.testView())

			m = send(m, tea.KeyPressMsg{Text: "/", Code: '/'})
			for _, r := range "page-two-only" {
				m = send(m, tea.KeyPressMsg{Text: string(r), Code: r})
			}
			if m.filter != "page-two-only" {
				t.Fatalf("typed filter is %q, want page-two-only", m.filter)
			}
			m = send(m, tea.KeyPressMsg{Code: tea.KeyEnter})
			// send drops the page command, so let the next update issue it.
			m.convLoading = false
			next, cmd := m.Update(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
			m = runCommands(t, next.(Model), cmd)
			if got := len(src.convCalls); got != 2 {
				t.Fatalf("setting a filter made %d conversation queries, want the two pages loaded one at a time", got)
			}
			matched := m.messageConversations()
			if len(matched) != 1 || matched[0].convID != "c_450" {
				t.Fatalf("filter returned %+v, want only page-two thread c_450", matched)
			}
			frame := ansi.Strip(strings.Join(m.messagesView(size[0], size[1]), "\n"))
			if !strings.Contains(frame, "1 thread") || strings.Contains(frame, "800 threads") {
				t.Fatalf("filtered footer does not count matching rows:\n%s", frame)
			}
			t.Logf("step type filter; action: type page-two-only and press Enter; frame:\n%s", frame)
		})
	}
}

func TestOpeningAnOldThreadReadsOnlyItsMessages(t *testing.T) {
	src := &fakeSource{snap: fakeSnapshot()}
	pageThreads(src, threadHistoryRows(500))
	src.convMsgs = map[string][]protocol.Message{
		"c_350": {
			{ID: "m_350_request", ConversationID: "c_350", From: "s_0000000000000001", To: "s_0000000000000002",
				Type: protocol.TypeRequest, Body: "the full body of thread 350", CreatedAt: t0.Add(-20 * 24 * time.Hour)},
			{ID: "m_350_reply", ConversationID: "c_350", From: "s_0000000000000002", To: "s_0000000000000001",
				Type: protocol.TypeReply, Body: "the reply in thread 350", CreatedAt: t0.Add(-20*24*time.Hour + time.Minute)},
		},
	}
	m := New(src)
	m.loc, m.now = time.UTC, func() time.Time { return t0 }
	m.tab, m.focus = messagesTab, focusFeed
	m = send(m, tea.WindowSizeMsg{Width: 120, Height: 34})
	m = refreshAndRun(t, m, src)
	m = loadAllConversationPages(t, m)

	// The list itself carries no message body.
	for _, row := range m.messageConversations() {
		if strings.Contains(row.lastLine, "the full body") {
			t.Fatalf("a list row carries a body: %q", row.lastLine)
		}
	}
	rows := m.messageConversations()
	for i, row := range rows {
		if row.convID == "c_350" {
			m.convSel = i
			break
		}
	}
	// The first selected row was already read after the load; opening another
	// thread is its own read.
	src.convMsgCalls = nil
	m = runCommands(t, m, m.wantConversationDetails())
	if len(src.convMsgCalls) != 1 || src.convMsgCalls[0] != "c_350" {
		t.Fatalf("opening the thread asked for %+v, want its own messages", src.convMsgCalls)
	}
	view := ansi.Strip(strings.Join(m.messagesView(120, 34), "\n"))
	if !strings.Contains(view, "the full body of thread 350") {
		t.Fatalf("the opened thread does not show its messages:\n%s", view)
	}
}

func TestThreadRemovalReloadsTheList(t *testing.T) {
	src := &fakeSource{snap: fakeSnapshot()}
	rows := threadHistoryRows(500)
	pageThreads(src, rows)
	m := New(src)
	m.loc, m.now = time.UTC, func() time.Time { return t0 }
	m.tab, m.focus = messagesTab, focusFeed
	m = send(m, tea.WindowSizeMsg{Width: 120, Height: 34})
	m = refreshAndRun(t, m, src)
	m = loadAllConversationPages(t, m)
	if got := len(m.messageConversations()); got != 500 {
		t.Fatalf("the list has %d threads, want 500", got)
	}

	// One thread leaves the gateway. A merge of page one would keep it, so the
	// screen must start the list again.
	remaining := append(append([]protocol.ConversationView{}, rows[:250]...), rows[251:]...)
	pageThreads(src, remaining)
	src.convVersion = 8
	m = refreshAndRun(t, m, src)
	m = loadAllConversationPages(t, m)
	got := m.messageConversations()
	if len(got) != 499 {
		t.Fatalf("the list has %d threads after the removal, want 499", len(got))
	}
	for _, row := range got {
		if row.convID == "c_250" {
			t.Fatal("the removed thread is still in the list")
		}
	}
	if view := ansi.Strip(strings.Join(m.messagesView(120, 34), "\n")); !strings.Contains(view, "499 threads") {
		t.Fatalf("the footer does not count the removed list:\n%s", view)
	}
}

func TestUnchangedThreadPollSendsNoRows(t *testing.T) {
	src := &fakeSource{snap: fakeSnapshot()}
	pageThreads(src, threadHistoryRows(500))
	m := New(src)
	m.loc, m.now = time.UTC, func() time.Time { return t0 }
	m.tab, m.focus = messagesTab, focusFeed
	m = send(m, tea.WindowSizeMsg{Width: 120, Height: 34})
	m = refreshAndRun(t, m, src)
	if src.convSentRows != conversationPageSize {
		t.Fatalf("the first load sent %d rows, want %d", src.convSentRows, conversationPageSize)
	}

	m = refreshAndRun(t, m, src)
	last := src.convCalls[len(src.convCalls)-1]
	if last.IfVersion != src.convVersion || last.Cursor != "" {
		t.Fatalf("the poll did not send the held version: %+v", last)
	}
	if src.convSentRows != conversationPageSize {
		t.Fatalf("an unchanged poll sent %d more rows", src.convSentRows-conversationPageSize)
	}
	if got := len(m.messageConversations()); got != conversationPageSize {
		t.Fatalf("the list lost rows on an unchanged poll: %d", got)
	}
}
