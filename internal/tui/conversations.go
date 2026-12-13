package tui

import (
	"context"
	"slices"
	"sort"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/niparis/agent-net/internal/protocol"
)

// conversationPageSize is how many stored threads one page holds. A lite page
// of 400 rows is about 200 KiB, under the gateway's response budget, and the
// whole list at today's size is a handful of pages.
const conversationPageSize = 400

// convDetail is the stored messages of one conversation, fetched when the
// owner selects it.
type convDetail struct {
	msgs []protocol.Message
	err  string
}

type conversationPageMsg struct {
	page  protocol.ConversationPage
	err   error
	first bool
}

type conversationMessagesMsg struct {
	id   string
	msgs []protocol.Message
	err  error
}

// messageConversations returns the rows the Messages tab draws. When the
// gateway has answered they are kept, and rebuilt when something changes;
// before that they are built from the feed on every read.
func (m Model) messageConversations() []messageConversation {
	if m.convLoaded {
		return m.convs
	}
	return m.buildConversations()
}

// selectedConversationIndex is the selected row. The stored list keeps its own
// cursor; before it loads, the selection follows the feed cursor.
func (m Model) selectedConversationIndex(rows []messageConversation) int {
	if m.convLoaded {
		return max(min(m.convSel, len(rows)-1), 0)
	}
	return max(slices.IndexFunc(rows, func(r messageConversation) bool { return slices.Contains(r.items, m.feedCur) }), 0)
}

// selectedConversation is the row the list has marked.
func (m Model) selectedConversation() (messageConversation, bool) {
	rows := m.messageConversations()
	if len(rows) == 0 {
		return messageConversation{}, false
	}
	return rows[m.selectedConversationIndex(rows)], true
}

// rebuildConversations builds the list again and keeps the same row selected.
func (m *Model) rebuildConversations() {
	selID := ""
	if m.convSel >= 0 && m.convSel < len(m.convs) {
		selID = m.convs[m.convSel].id
	}
	m.convs = m.buildConversations()
	if i := slices.IndexFunc(m.convs, func(r messageConversation) bool { return r.id == selID }); i >= 0 {
		m.convSel = i
	}
	m.convSel = min(m.convSel, max(len(m.convs)-1, 0))
}

// buildConversations makes the one list: the live feed grouped into rows, with
// the stored rows folded in. A conversation the owner has just exchanged is
// there from the feed before the next page arrives. The sub-tab, the filters
// and the sort run on these rows; the gateway is not asked again.
func (m Model) buildConversations() []messageConversation {
	rows := m.feedConversations()
	byID, byWorker := map[string]int{}, map[string]int{}
	index := func(i int, id, worker string) {
		byID[id] = i
		if _, ok := byWorker[worker]; !ok && worker != "" {
			byWorker[worker] = i
		}
	}
	for i, r := range rows {
		index(i, r.id, r.workerSession)
	}
	workers := m.snapshotWorkers()
	for _, v := range m.storedConvs {
		worker, owner := v.WorkerSession, firstNonEmpty(v.WorkerOwner, v.From)
		if worker == "" {
			worker, owner, _ = workerPair(v.From, v.To, workers)
		}
		i, ok := byID[v.ID]
		if !ok && worker != "" {
			i, ok = byWorker[worker]
		}
		if !ok {
			i = len(rows)
			rows = append(rows, messageConversation{id: v.ID})
			index(i, v.ID, worker)
		}
		foldStored(&rows[i], v, worker, owner)
	}
	return m.visibleConversations(rows)
}

// foldStored adds one gateway row to a list row, which is either empty or
// already holds the live messages of the same conversation.
func foldStored(r *messageConversation, v protocol.ConversationView, worker, owner string) {
	empty := !r.stored && len(r.items) == 0
	system, kind := v.System, systemOther
	if v.System {
		kind, _ = classifySystemMessage("agent-net", firstNonEmpty(v.SystemLine, v.LastLine))
	}
	if k, ok := classifySystemMessage("", v.LastLine); ok {
		system, kind = true, k
	}
	if empty {
		r.cto = v.FromCTO
		if system {
			r.recipient = firstNonEmpty(v.SystemTo, v.To)
		}
	}
	if empty || v.At.After(r.at) {
		r.at, r.lastLine, r.state, r.lastMsgID, r.typ = v.At, sanitize(v.LastLine), v.State, v.LastMessageID, v.Type
	}
	r.typ = firstNonEmpty(r.typ, v.Type)
	r.lastMsgID = firstNonEmpty(r.lastMsgID, v.LastMessageID)
	if worker != "" {
		// The gateway counts a worker's content messages across all of its
		// conversations; the live feed sees only recent events.
		r.count = v.Count
		if r.workerSession == "" {
			r.worker, r.workerSession, r.workerOwner = true, worker, owner
		}
	} else {
		r.count = max(r.count, v.Count)
	}
	r.stored, r.convID = true, v.ID
	if r.from == "" {
		r.from, r.to = v.From, v.To
	}
	if r.fromName == "" {
		r.fromName, r.toName = v.FromName, v.ToName
	}
	if task := sanitize(v.Task); task != "" {
		r.task = task
	}
	r.system = r.system || system
	if kind != systemOther {
		r.systemKind = kind
	}
	r.ownerNamed = r.ownerNamed || v.OwnerNamed || v.OwnerInstruction
	r.blocked = r.blocked || v.Blocked
	if r.peakHour == 0 && r.medianHour == 0 {
		r.peakHour, r.medianHour = v.PeakHour, v.MedianHour
	}
	r.fromHarness = firstNonEmpty(r.fromHarness, v.FromHarness)
	r.toHarness = firstNonEmpty(r.toHarness, v.ToHarness)
}

// partyName prefers the session name the screen already knows and falls back
// to the name the gateway stored, so an old conversation still has a label.
// A session whose record is gone is an ended session, never an unknown one.
func (m Model) partyName(id, fallback string) string {
	if name := m.conversationName(id); name != "ended session" {
		return name
	}
	if fallback != "" {
		return sanitize(fallback)
	}
	return "ended session"
}

// conversationCmd asks for one page. first replaces the first page and keeps
// the older pages already loaded; a later page is appended. Only the first
// page carries the version the screen holds, so a poll of an unchanged list
// costs one small answer.
func (m Model) conversationCmd(cursor string, first bool) tea.Cmd {
	src := m.src
	version := uint64(0)
	if first {
		version = m.convVersion
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), Timeout)
		defer cancel()
		page, err := src.Conversations(ctx, protocol.QueryConversations{
			Cursor: cursor, Limit: conversationPageSize, Lite: true, IfVersion: version,
		})
		return conversationPageMsg{page: page, err: err, first: first}
	}
}

// conversationMessagesCmd reads one conversation's stored messages.
func (m Model) conversationMessagesCmd(id string) tea.Cmd {
	src := m.src
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), Timeout)
		defer cancel()
		msgs, err := src.ConversationMessages(ctx, id)
		return conversationMessagesMsg{id: id, msgs: msgs, err: err}
	}
}

// wantConversations loads every page of the stored list in the background, so
// the whole thread history is on the screen after the first page. The list is
// usable while the older pages arrive. A page that arrives for the first time
// starts the next one.
func (m *Model) wantConversations() tea.Cmd {
	if m.tab != messagesTab || m.help || !m.convLoaded || m.convNext == "" || m.convLoading {
		return nil
	}
	m.convLoading = true
	return m.conversationCmd(m.convNext, false)
}

// wantConversationDetails fetches the stored messages of the selected row.
// It runs from Update, never from View.
func (m *Model) wantConversationDetails() tea.Cmd {
	if m.tab != messagesTab || m.help {
		return nil
	}
	row, ok := m.selectedConversation()
	if !ok || row.event || row.convID == "" {
		return nil
	}
	// A live feed row already has its messages; the gateway read is for a
	// stored row, including one the feed also has a few recent lines of.
	if !row.stored && len(row.items) > 0 {
		return nil
	}
	if _, ok := m.convDetail[row.convID]; ok {
		return nil
	}
	if m.convDetailLoading[row.convID] {
		return nil
	}
	m.convDetailLoading[row.convID] = true
	return m.conversationMessagesCmd(row.convID)
}

// applyConversationPage keeps the stored rows and rebuilds the list the screen
// draws. A first page refreshes the newest rows and leaves older loaded pages
// in place; a later page appends.
func (m *Model) applyConversationPage(msg conversationPageMsg) {
	m.convLoading = false
	if msg.err != nil {
		m.convErr = sanitize(msg.err.Error())
		return
	}
	if msg.page.NotModified {
		if msg.page.Version != 0 {
			m.convVersion = msg.page.Version
		}
		return
	}
	m.convErr = ""
	m.convTotal = msg.page.Total
	if msg.page.Version != 0 {
		m.convVersion = msg.page.Version
	}
	// A list that was already complete stays complete: a poll of page one
	// finds every thread that changed, because a changed thread is the newest
	// row of the page. Only a load that is still walking pages keeps the cursor.
	wasComplete := m.convLoaded && m.convNext == ""
	// A thread left the list. Page one cannot say which older row went, so
	// start again from this page and load the rest.
	reload := msg.first && msg.page.Total < len(m.storedConvs)
	if reload {
		m.storedConvs = m.storedConvs[:0]
	}
	held := make(map[string]int, len(m.storedConvs))
	for i, v := range m.storedConvs {
		held[v.ID] = i
	}
	for _, v := range msg.page.Conversations {
		i, ok := held[v.ID]
		switch {
		case !ok:
			m.storedConvs = append(m.storedConvs, v)
		case msg.first:
			// Page one is the newest word on a thread; an older page is not.
			m.storedConvs[i] = v
		}
	}
	switch {
	case reload || !msg.first:
		m.convNext = msg.page.Next
	case wasComplete:
		m.convNext = ""
	case m.convNext != "" && len(m.storedConvs) > len(msg.page.Conversations):
		// Older pages are already loaded. Keep the cursor for the next page
		// that is still missing instead of walking back to page two on every
		// refresh.
	default:
		m.convNext = msg.page.Next
	}
	if reload || len(m.storedConvs) > 0 || (msg.first && msg.page.Total > 0) {
		m.convLoaded = true
	}
	sort.SliceStable(m.storedConvs, func(i, j int) bool {
		if m.storedConvs[i].At.Equal(m.storedConvs[j].At) {
			return m.storedConvs[i].ID > m.storedConvs[j].ID
		}
		return m.storedConvs[i].At.After(m.storedConvs[j].At)
	})
	m.rebuildConversations()
}

func (m *Model) applyConversationMessages(msg conversationMessagesMsg) {
	delete(m.convDetailLoading, msg.id)
	if msg.err != nil {
		m.convDetail[msg.id] = convDetail{err: bodyError(msg.err)}
		return
	}
	m.convDetail[msg.id] = convDetail{msgs: msg.msgs}
}

// conversationChat returns the chat lines of a conversation, oldest first: the
// stored messages, then the feed lines that arrived after the fetched page. A
// system group shows one line per notice and then the stored messages, which
// are those of its newest notice.
func (m Model) conversationChat(c messageConversation, w int) []string {
	if c.event {
		return []string{sDim.Render("System event")}
	}
	var msgs []threadMsg
	seen := map[string]bool{}
	selectedID := ""
	if it := m.feedItemAt(m.feedCur); it != nil && !c.system {
		selectedID = it.MsgID
	}
	detail := m.convDetail[c.convID]
	if detail.err == "" {
		for i := len(detail.msgs) - 1; i >= 0; i-- {
			msg := detail.msgs[i]
			if msg.ID == "" || seen[msg.ID] {
				continue
			}
			seen[msg.ID] = true
			state := msg.State
			// The page is fetched once, so only the feed sees a later withdrawal.
			if it := m.feed.byMsg[msg.ID]; it != nil && it.State == protocol.StateWithdrawn {
				state = it.State
			}
			msgs = append(msgs, threadMsg{id: msg.ID, parent: msg.ParentID, from: msg.From, state: state, workerSession: c.workerSession,
				fromCTO: msg.FromCTO, ownerInstruction: msg.OwnerInstruction, at: msg.CreatedAt, body: msg.Body,
				selected: msg.ID == selectedID})
		}
	}
	if !c.system {
		for _, i := range c.items {
			it := m.feed.items[i]
			if it.MsgID != "" && seen[it.MsgID] {
				continue
			}
			seen[it.MsgID] = true
			body := it.Body
			if body == "" {
				body = m.missingMessageBody(it)
			}
			msgs = append(msgs, threadMsg{id: it.MsgID, parent: it.Parent, from: it.From, state: it.State, workerSession: c.workerSession,
				fromCTO: it.FromCTO, ownerInstruction: it.OwnerInstruction, at: it.At, body: body,
				bodyMissing: it.Body == "", selected: i == m.feedCur})
		}
	}
	var out []string
	// The group holds its notices newest first; the pane reads oldest first.
	for i := len(c.systemLines) - 1; i >= 0; i-- {
		for _, wrapped := range wrap(c.systemLines[i], w) {
			out = append(out, sDim.Render(wrapped))
		}
	}
	if len(out) > 0 && len(msgs) > 0 {
		out = append(out, "")
	}
	out = append(out, m.threadLines(msgs, w)...)
	switch {
	case len(out) > 0:
		return out
	case detail.err != "":
		return []string{sDim.Render(clip(detail.err, w))}
	case c.system || c.stored || m.convDetailLoading[c.convID]:
		return []string{sDim.Render("loading messages")}
	}
	return nil
}

// lipglossAccent is the selected-row and owner-marker colour.
func lipglossAccent(s string) string {
	return lipgloss.NewStyle().Foreground(roleAccent).Render(s)
}
