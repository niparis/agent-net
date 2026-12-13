package tui

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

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

// selectedConversationIndex is the selected row.
func (m Model) selectedConversationIndex(rows []messageConversation) int {
	return max(min(m.convSel, len(rows)-1), 0)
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
	b := conversationBuild{
		byID:     map[string]int{},
		byWorker: map[string]int{},
		parent:   map[string]string{},
		workers:  m.feedWorkers(),
	}
	for i, it := range m.feed.items {
		if it.isMessage() {
			m.foldFeedItem(&b, i, it)
		}
	}
	for _, v := range m.storedConvs {
		worker, owner := v.WorkerSession, firstNonEmpty(v.WorkerOwner, v.From)
		if worker == "" {
			worker, owner, _ = workerPair(v.From, v.To, b.workers)
		}
		b.foldStored(v, worker, owner)
	}
	return m.visibleConversations(b.rows)
}

// conversationBuild holds the indexes a build needs while it adds one message
// at a time, so a row is found without a scan.
type conversationBuild struct {
	rows     []messageConversation
	byID     map[string]int
	byWorker map[string]int
	parent   map[string]string
	workers  map[string]string
}

// foldFeedItem adds one live message to its row, creating the row when it is
// new. A message with the reserved sender at one end is a system conversation
// even before its body is fetched; that is what keeps a notice out of Workers.
func (m Model) foldFeedItem(b *conversationBuild, idx int, it *feedItem) {
	kind, classified := classifySystemMessage(it.From, firstNonEmpty(it.Body, it.Snippet))
	system := classified || touchesAgentNet(it.From, it.To)
	workerSession, workerOwner := "", ""
	worker := false
	if !system {
		workerSession, workerOwner, worker = workerPair(it.From, it.To, b.workers)
	}
	id := conversationRowID(it, b.parent, system, workerSession)
	b.parent[it.MsgID] = id
	i, ok := b.byID[id]
	if !ok {
		i = len(b.rows)
		b.rows = append(b.rows, messageConversation{
			id: id, worker: worker, workerSession: workerSession, workerOwner: workerOwner,
			from: it.From, to: it.To,
			fromHarness: m.partyHarness(it.From), toHarness: m.partyHarness(it.To),
		})
		b.byID[id] = i
		if worker {
			if _, exists := b.byWorker[workerSession]; !exists {
				b.byWorker[workerSession] = i
			}
		}
	}
	r := &b.rows[i]
	switch {
	case strings.HasPrefix(id, "pair:"):
		// A pair row's gateway conversation is the same pair id.
		r.convID = id
	case it.ConversationID != "":
		r.convID = it.ConversationID
	}
	r.items = append(r.items, idx)
	r.ownerNamed = r.ownerNamed || it.OwnerInstruction != ""
	r.blocked = r.blocked || reportsBlocked(it.Body)
	if r.task == "" && protocol.IsWorkerTask(protocol.Message{WorkerTask: it.WorkerTask, Type: it.Type, ParentID: it.Parent, Body: it.Body}) {
		r.task = sanitize(protocol.WorkerTaskSummary(it.Body))
	}
	if !workerNoticeLifecycle(it.Body) {
		r.count++
		activity := it.At
		if it.Updated.After(activity) {
			activity = it.Updated
		}
		if activity.After(r.at) {
			r.at = activity
		}
	}
	r.cto = r.cto || it.FromCTO
	// The newest message sets the line the list shows and the state it reads,
	// so nothing has to look at the feed again after the rows are built.
	r.lastLine = firstNonEmpty(it.Snippet, m.missingMessageBody(it))
	r.typ, r.state, r.lastTo = it.Type, it.State, it.To
	if system {
		r.system = true
		if classified {
			r.systemKind = kind
		}
		r.recipient = otherParty(it.From, it.To)
	}
}

// touchesAgentNet tells whether a thread has the reserved sender at one end.
// Such a thread is System, never a worker or a pair of sessions.
func touchesAgentNet(from, to string) bool {
	return from == "agent-net" || to == "agent-net"
}

// otherParty is the party of a thread that is not the reserved sender: the
// lead a notice went to, or the lead that wrote to agent-net. The System group
// names it, so a row never reads as a notice to agent-net itself.
func otherParty(from, to string) string {
	if to == "agent-net" {
		return from
	}
	return to
}

// conversationRowID is the row a live message joins. A worker run is one row
// per worker. A system notice is its gateway conversation, so its replies join
// it. Every other conversation is one row per unordered pair, even when the
// messages were stored under several conversation ids.
func conversationRowID(it *feedItem, parents map[string]string, system bool, workerSession string) string {
	switch {
	case workerSession != "" && !system:
		return "worker:" + workerSession
	case system:
		return firstNonEmpty(it.ConversationID, firstNonEmpty(parents[it.Parent], it.MsgID))
	}
	return firstNonEmpty(messagePairID(it.From, it.To), firstNonEmpty(it.ConversationID, firstNonEmpty(parents[it.Parent], it.MsgID)))
}

// foldStored adds one gateway row to the list, creating it when the feed holds
// no message of that conversation yet.
func (b *conversationBuild) foldStored(v protocol.ConversationView, worker, owner string) {
	if touchesAgentNet(v.From, v.To) {
		// The gateway can file the reserved sender's thread under a worker row
		// named agent-net. That sender is never a worker, so the thread is a
		// System thread, as a live message with the sender at one end is.
		worker, owner = "", ""
	}
	i, ok := b.byID[v.ID]
	if !ok && worker != "" {
		i, ok = b.byWorker[worker]
	}
	if !ok {
		i = len(b.rows)
		b.rows = append(b.rows, messageConversation{id: v.ID})
		b.byID[v.ID] = i
		if _, exists := b.byWorker[worker]; !exists && worker != "" {
			b.byWorker[worker] = i
		}
	}
	foldStored(&b.rows[i], v, worker, owner)
}

// foldStored adds one gateway row to a list row, which is either empty or
// already holds the live messages of the same conversation.
func foldStored(r *messageConversation, v protocol.ConversationView, worker, owner string) {
	empty := !r.stored && len(r.items) == 0
	system, kind := v.System || touchesAgentNet(v.From, v.To), systemOther
	if v.System {
		kind, _ = classifySystemMessage("agent-net", firstNonEmpty(v.SystemLine, v.LastLine))
	}
	if k, ok := classifySystemMessage("", v.LastLine); ok {
		system, kind = true, k
	}
	if empty {
		r.cto = v.FromCTO
		if system {
			r.recipient = firstNonEmpty(v.SystemTo, otherParty(v.From, v.To))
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

// wantConversations loads older pages as the owner reaches them. An active
// filter walks pages in order so its results cover the full stored list.
func (m *Model) wantConversations() tea.Cmd {
	filtered := m.uiFilter != "" || m.filter != "" || m.threadProject != ""
	if m.tab != messagesTab || m.help || !m.convLoaded || m.convNext == "" || m.convLoading ||
		(!filtered && (len(m.convs) == 0 || m.selectedConversationIndex(m.convs) < len(m.convs)-1)) {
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

// lipglossAccent is the selected-row and owner-marker colour.
func lipglossAccent(s string) string {
	return lipgloss.NewStyle().Foreground(roleAccent).Render(s)
}

// messageSubtab is the Messages tab's three views. They are switched the same
// way as the Quotas sub-tabs: tab and shift+tab cycle them.
type messageSubtab int

const (
	messageAgents messageSubtab = iota
	messageWorkers
	messageSystem
)

// systemKind names what agent-net sent by itself. The order is the order of
// the inventory; the screen groups by kind and recipient, never by message.
type systemKind int

const (
	systemOther systemKind = iota
	systemIdleCheck
	systemAutonomyContinue
	systemReplyReminder
	systemLoopTick
	systemStepTask
	systemStepReminder
	systemStuckStep
	systemChiefBriefWake
	systemChiefAskBatch
	systemUndelivered
	systemWaitingNotice
	systemWakeFailed
	systemWorkerNotStarted
	systemStepResult
	systemStepClosed
	systemMemberBlocked
	systemNativeMCPRemoved
)

type systemKindLabel struct {
	kind     systemKind
	singular string
	plural   string
}

// systemKindLabels is the one table the classifier and the screen share.
var systemKindLabels = []systemKindLabel{
	{systemIdleCheck, "idle check", "idle checks"},
	{systemAutonomyContinue, "autonomy continue", "autonomy continues"},
	{systemReplyReminder, "reply reminder", "reply reminders"},
	{systemLoopTick, "loop tick", "loop ticks"},
	{systemStepTask, "step task", "step tasks"},
	{systemStepReminder, "step reminder", "step reminders"},
	{systemStuckStep, "stuck step", "stuck steps"},
	{systemChiefBriefWake, "chief brief wake", "chief brief wakes"},
	{systemChiefAskBatch, "chief ask batch", "chief ask batches"},
	{systemUndelivered, "undelivered notice", "undelivered notices"},
	{systemWaitingNotice, "waiting notice", "waiting notices"},
	{systemWakeFailed, "wake failed", "wake failures"},
	{systemWorkerNotStarted, "worker not started", "workers not started"},
	{systemStepResult, "step result", "step results"},
	{systemStepClosed, "step closed", "steps closed"},
	{systemMemberBlocked, "member blocked", "members blocked"},
	{systemNativeMCPRemoved, "native MCP removed", "native MCP removed"},
	{systemOther, "other notice", "other notices"},
}

func (k systemKind) label(plural bool) string {
	for _, l := range systemKindLabels {
		if l.kind == k {
			if plural {
				return l.plural
			}
			return l.singular
		}
	}
	return "other notice"
}

// classifySystemMessage names one of agent-net's own messages by its first
// marker or words. It is the only classifier: the tab, the grouping and the
// tests read this table. Native MCP removed is sent by the owner session, so
// that one is matched by its words before the sender check.
func classifySystemMessage(from, body string) (systemKind, bool) {
	b := strings.TrimSpace(body)
	if b == "" {
		return systemOther, false
	}
	lower := strings.ToLower(b)
	if strings.Contains(lower, "moved to agent-net; restart this session") ||
		strings.HasPrefix(lower, "agent-net: the mcp server") {
		return systemNativeMCPRemoved, true
	}
	if from != "agent-net" {
		return systemOther, false
	}
	switch {
	case strings.HasPrefix(b, "[agent-net worker notice]") && strings.Contains(lower, "status: not started"):
		return systemWorkerNotStarted, true
	case strings.HasPrefix(b, "[agent-net step task reminder"):
		return systemStepReminder, true
	case strings.HasPrefix(b, "[agent-net step task"):
		return systemStepTask, true
	case strings.HasPrefix(b, "[agent-net step result]"):
		return systemStepResult, true
	case strings.HasPrefix(b, "[agent-net step closed]"):
		return systemStepClosed, true
	case strings.HasPrefix(b, "[agent-net] check:"):
		return systemIdleCheck, true
	case strings.HasPrefix(b, "[agent-net] continue:"):
		return systemAutonomyContinue, true
	case strings.HasPrefix(b, "[agent-net] reminder:"):
		return systemReplyReminder, true
	case strings.HasPrefix(b, "[agent-net] Loop:"):
		return systemLoopTick, true
	case strings.HasPrefix(b, "Daily brief due for"):
		return systemChiefBriefWake, true
	case strings.HasPrefix(b, "Chief of staff:") || strings.HasPrefix(b, "The chief of staff sent you ask"):
		return systemChiefAskBatch, true
	case strings.Contains(lower, "is waiting for its user's"):
		return systemWaitingNotice, true
	case strings.Contains(lower, "could not be woken"):
		return systemWakeFailed, true
	case strings.Contains(lower, "was not delivered") || strings.Contains(lower, "may not have arrived") ||
		strings.Contains(lower, "expired after"):
		return systemUndelivered, true
	case strings.Contains(lower, "is blocked or waiting"):
		return systemMemberBlocked, true
	case strings.Contains(lower, "has waited") && strings.Contains(lower, "nobody claimed it"):
		return systemStuckStep, true
	}
	return systemOther, true
}

// burstRule is the burst marker's only rule: the busiest hour holds at least
// 20 messages and more than three times the thread's own median hourly count.
func burstRule(peak, median int) bool {
	return peak >= 20 && peak > 3*median
}

// hourlyCounts buckets the given times into hours and returns the busiest and
// median counts. It is used when an older gateway does not send the fields.
func hourlyCounts(times []time.Time) (peak, median int) {
	if len(times) == 0 {
		return 0, 0
	}
	counts := map[int64]int{}
	for _, t := range times {
		counts[t.Unix()/3600]++
	}
	hours := make([]int, 0, len(counts))
	for _, n := range counts {
		hours = append(hours, n)
	}
	sort.Ints(hours)
	peak = hours[len(hours)-1]
	mid := len(hours) / 2
	if len(hours)%2 == 1 {
		median = hours[mid]
	} else {
		median = (hours[mid-1] + hours[mid]) / 2
	}
	return peak, median
}

// threadTab says which sub-tab a row belongs to. A conversation agent-net sent
// a message in is System, a worker run is Workers, and every other pair is
// Agents (including the owner's own threads).
func (m Model) threadTab(c messageConversation) messageSubtab {
	if c.system || c.from == "agent-net" {
		return messageSystem
	}
	if c.worker {
		return messageWorkers
	}
	return messageAgents
}

// partyHarness is the harness the snapshot knows for a session. agent-net's
// reserved sender has no session record.
func (m Model) partyHarness(id string) string {
	if id == "agent-net" {
		return "agent-net"
	}
	if a, ok := m.agentByID(id); ok {
		return a.Harness
	}
	return ""
}

// reportsBlocked tells whether a body reports an action that is blocked. The
// words are narrow on purpose: the worker brief says "if you are blocked", and
// that is not a report.
func reportsBlocked(body string) bool {
	lower := strings.ToLower(body)
	for _, marker := range []string{"blocked on ", "blocked by ", "blocked:", "is blocked", "i am blocked", "i'm blocked", "we are blocked"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// partyType names a sender's kind: session, worker, app or system. The owner's
// pseudo-session is a session. A bot session is a connected app. An empty
// harness with no live session is an ended session.
func (m Model) partyType(id, harness string) string {
	if id == "agent-net" || harness == "agent-net" {
		return "system"
	}
	if a, ok := m.agentByID(id); ok {
		if a.Worker != nil {
			return "worker"
		}
		if a.Harness == "bot" {
			return "app"
		}
		return "session"
	}
	switch harness {
	case "bot":
		return "app"
	case "":
		return "ended"
	}
	return "session"
}

// typeTag is the compact sender type shown beside a name. A plain session is
// left unmarked to save room; the legend says so.
func (m Model) typeTag(id, harness string) string {
	switch m.partyType(id, harness) {
	case "app":
		return " (app)"
	case "worker":
		return " (worker)"
	case "system":
		return " (system)"
	}
	return ""
}

// sessionProject is the project a session works in. The repo check wins over
// the profile's claim, as everywhere else in the TUI.
func (m Model) sessionProject(id string) string {
	if a, ok := m.agentByID(id); ok {
		return firstNonEmpty(firstNonEmpty(a.Repo.Project, a.Profile.Project), a.ProjectDisplayName)
	}
	return ""
}

// threadMatches applies the project filter. A thread matches when either party
// does; an ended session with no project stays out of a named filter and in the
// all view.
func threadMatches(c messageConversation, want string, of func(string) string) bool {
	return want == "" || of(c.from) == want || of(c.to) == want
}

// threadMatchesText is the existing / search, over the same facts the list
// shows. Bodies are searched when the feed holds them.
func (m Model) threadMatchesText(c messageConversation, needle string) bool {
	if needle == "" {
		return true
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s %s %s %s %s %s %s ", c.from, c.to, c.fromName, c.toName,
		c.lastLine, c.task, m.conversationName(c.from), m.conversationName(c.to))
	if c.system {
		b.WriteString(c.systemKind.label(false) + " " + c.systemKind.label(true) + " " + c.recipient)
	}
	for _, i := range c.items {
		if it := m.feedItemAt(i); it != nil {
			fmt.Fprintf(&b, "%s %s %s %s %s ", it.From, it.To, it.Snippet, it.Type, it.Body)
		}
	}
	return strings.Contains(strings.ToLower(b.String()), needle)
}

// visibleConversations applies the active sub-tab, the project
// filter, the text search, and the sort. Grouping runs on rows the screen
// already holds: no gateway call is made here.
func (m Model) visibleConversations(rows []messageConversation) []messageConversation {
	needle := strings.ToLower(firstNonEmpty(m.uiFilter, m.filter))
	out := make([]messageConversation, 0, len(rows))
	for _, r := range rows {
		if m.threadTab(r) != m.messageSubtab {
			continue
		}
		if !threadMatches(r, m.threadProject, m.sessionProject) || !m.threadMatchesText(r, needle) {
			continue
		}
		out = append(out, r)
	}
	if m.messageSubtab == messageSystem {
		out = m.systemThreads(out)
		for i, it := range m.feed.items {
			if it.isMessage() {
				continue
			}
			if needle != "" && !strings.Contains(strings.ToLower(m.infoText(it)), needle) {
				continue
			}
			out = append(out, messageConversation{id: fmt.Sprintf("event-%d", i), items: []int{i}, at: it.At, event: true})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if m.messageSubtab == messageSystem {
			if out[i].today != out[j].today {
				return out[i].today > out[j].today
			}
		}
		return newerThread(out[i], out[j])
	})
	return out
}

// newerThread is the list's order: the latest first, with ids breaking a tie.
func newerThread(a, b messageConversation) bool {
	if a.at.Equal(b.at) {
		return a.id > b.id
	}
	return a.at.After(b.at)
}

// systemThreads groups system messages by kind and recipient. Each stored
// system message is its own conversation, so the count and the today figure
// are sums over the rows the TUI holds.
func (m Model) systemThreads(rows []messageConversation) []messageConversation {
	// Newest first, so a group starts from its newest row and keeps its lines
	// in that order.
	sort.SliceStable(rows, func(i, j int) bool { return newerThread(rows[i], rows[j]) })
	groups := map[string]*messageConversation{}
	for _, r := range rows {
		to := r.recipient
		if to == "" {
			to = r.to
		}
		key := fmt.Sprintf("%d\x00%s", r.systemKind, to)
		g := groups[key]
		if g == nil {
			g = &messageConversation{
				id: "system:" + key, system: true, systemKind: r.systemKind,
				from: "agent-net", to: to, recipient: to, toName: r.toName,
				at: r.at, convID: r.convID,
			}
			groups[key] = g
		}
		g.count += max(r.count, 1)
		g.items = append(g.items, r.items...)
		line := r.lastLine
		if line != "" {
			g.lastLine = firstNonEmpty(g.lastLine, line)
			g.systemLines = append(g.systemLines, m.clock(r.at)+"  "+line)
		}
		if m.sameDay(r.at, m.now()) {
			g.today++
		}
		if g.toName == "" {
			name := m.conversationName(to)
			if name == "ended session" {
				if to == r.to {
					name = r.toName
				} else {
					name = ""
				}
			}
			g.toName = name
		}
	}
	out := make([]messageConversation, 0, len(groups))
	for _, g := range groups {
		out = append(out, *g)
	}
	return out
}

func (m Model) sameDay(a, b time.Time) bool {
	a, b = a.In(m.loc), b.In(m.loc)
	return a.Year() == b.Year() && a.YearDay() == b.YearDay()
}

// threadState is the label the owner asked for: waiting for a reply, answered,
// or held at the gateway. A failed or expired request keeps its own word.
func (m Model) threadState(c messageConversation) string {
	if c.system {
		return ""
	}
	typ, state := c.typ, c.state
	switch {
	case state == protocol.StateWithdrawn:
		return "withdrawn"
	case state == protocol.StateHeldBySession:
		return "held"
	case state == protocol.StateFailed:
		return "failed"
	case state == protocol.StateExpired:
		return "timed out"
	case typ == protocol.TypeRequest && state != protocol.StateReplied && state != protocol.StateAcknowledged:
		if held := m.gatewayHeld(c); held > 0 {
			return fmt.Sprintf("gw %d", held)
		}
		return "waiting"
	case typ == protocol.TypeReply || state == protocol.StateReplied || state == protocol.StateAcknowledged:
		return "answered"
	}
	return ""
}

// gatewayHeld is the recipient's held count from the snapshot. The gateway
// already reports it; no extra read is made.
func (m Model) gatewayHeld(c messageConversation) int {
	to := firstNonEmpty(c.lastTo, c.to)
	if a, ok := m.agentByID(to); ok {
		return a.GatewayHeld
	}
	return 0
}

// threadBurst applies the rule to the stored fields, or to the feed times when
// an older gateway did not send them.
func (m Model) threadBurst(c messageConversation) bool {
	if burstRule(c.peakHour, c.medianHour) {
		return true
	}
	var times []time.Time
	for _, i := range c.items {
		if it := m.feedItemAt(i); it != nil && it.isMessage() {
			times = append(times, it.At)
		}
	}
	peak, median := hourlyCounts(times)
	return burstRule(peak, median)
}
