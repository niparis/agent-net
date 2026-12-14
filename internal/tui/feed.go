package tui

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/niparis/agent-net/internal/protocol"
)

// maxFeedItems is how many feed lines are kept.
const maxFeedItems = 300

// maxSnippetRunes caps the first line of a body that the feed keeps.
const maxSnippetRunes = 500

// snippetState says whether the first line of a message body was fetched. A
// fetch happens once per message, in the background.
type snippetState int

const (
	snipNone snippetState = iota
	snipLoading
	snipDone
	snipFailed
)

// Message states in the order a message passes through them. A later event
// never moves a message back (a late "delivered" after "replied" keeps "replied").
var stateRank = map[string]int{
	protocol.StateStored:        0,
	protocol.StateDispatched:    1,
	protocol.StateDelivered:     2,
	protocol.StateHeldBySession: 2,
	protocol.StateReplied:       3,
	protocol.StateAcknowledged:  3,
	protocol.StateFailed:        4,
	protocol.StateExpired:       4,
	protocol.StateWithdrawn:     5,
}

// feedItem is one line of the message feed. A message is one item whose state
// follows its events. Other events (a machine connecting, a refused send) are
// items with no message.
type feedItem struct {
	EventID          int64
	At               time.Time
	Updated          time.Time
	Kind             string // kind of the first event
	MsgID            string // set for a message
	From             string // sender session ID
	To               string // recipient session ID
	Type             string // request, reply or notification
	ConversationID   string // conversation containing the message
	Parent           string // the message this one answers
	State            string
	FromCTO          bool
	WorkerTask       *bool
	OwnerInstruction string
	Detail           string
	Host             string // machine of a node event
	Session          string // session of a session.new event
	// Snippet is the first line of the body, when this machine has a session
	// in the conversation. Snip says whether it was fetched.
	Snippet   string
	Body      string
	BodyError string
	Snip      snippetState
}

func (it *feedItem) isMessage() bool { return it.MsgID != "" }

// feed keeps the recent events of the network, as the daemon serves them.
type feed struct {
	lastID int64
	items  []*feedItem // oldest first
	byMsg  map[string]*feedItem
}

func newFeed() feed { return feed{byMsg: map[string]*feedItem{}} }

// apply adds events, oldest first. Events at or before the last seen ID are
// ignored, so a repeated poll changes nothing.
func (f *feed) apply(evs []protocol.FeedEvent) {
	for _, e := range evs {
		if e.ID <= f.lastID {
			continue
		}
		f.lastID = e.ID
		switch {
		case strings.HasPrefix(e.Kind, "msg.") && e.MessageID != "":
			f.applyMessage(e)
		case e.Kind == "msg.refused":
			f.add(&feedItem{EventID: e.ID, At: e.Time, Kind: e.Kind, From: e.SessionID, Detail: e.Detail, State: "refused"})
		case e.Kind == "node.connected" || e.Kind == "node.disconnected" || e.Kind == "node.enrolled":
			f.add(&feedItem{EventID: e.ID, At: e.Time, Kind: e.Kind, Host: e.Hostname, Detail: e.Detail})
		case strings.HasPrefix(e.Kind, "worker."):
			f.add(&feedItem{EventID: e.ID, At: e.Time, Kind: e.Kind, Session: e.SessionID, Host: e.Hostname, Detail: e.Detail})
		case strings.HasPrefix(e.Kind, "session."):
			f.add(&feedItem{EventID: e.ID, At: e.Time, Kind: e.Kind, Session: e.SessionID, Host: e.Hostname, Detail: e.Detail})
		}
	}
}

func (f *feed) add(it *feedItem) {
	f.items = append(f.items, it)
	if len(f.items) > maxFeedItems {
		drop := len(f.items) - maxFeedItems
		for _, old := range f.items[:drop] {
			if old.MsgID != "" {
				delete(f.byMsg, old.MsgID)
			}
		}
		f.items = append([]*feedItem(nil), f.items[drop:]...)
	}
}

func (f *feed) applyMessage(e protocol.FeedEvent) {
	state := strings.TrimPrefix(e.Kind, "msg.")
	if _, ok := stateRank[state]; !ok {
		return
	}
	it := f.byMsg[e.MessageID]
	if it == nil {
		it = &feedItem{EventID: e.ID, At: e.Time, Kind: e.Kind, MsgID: e.MessageID, Parent: e.Parent, State: state}
		f.byMsg[e.MessageID] = it
		f.add(it)
	}
	if e.Time.After(it.Updated) {
		it.Updated = e.Time
	}
	if e.ConversationID != "" {
		it.ConversationID = e.ConversationID
	}
	it.FromCTO = it.FromCTO || e.FromCTO || (e.Kind == "msg.stored" && parseDetail(e.Detail)["by"] == "cto")
	if it.Parent == "" {
		it.Parent = e.Parent
	}
	// The ends and the type come with the event; a message whose row is gone
	// (old data) is read from the detail of the stored event.
	if it.From == "" {
		it.From = e.From
	}
	if it.To == "" {
		it.To = e.To
	}
	if it.Type == "" {
		it.Type = e.Type
	}
	if e.Kind == "msg.stored" {
		d := parseDetail(e.Detail)
		if it.From == "" {
			it.From = e.SessionID
		}
		if it.To == "" {
			it.To = d["to"]
		}
		if it.Type == "" {
			it.Type = d["type"]
		}
	}
	if stateRank[state] >= stateRank[it.State] {
		it.State = state
		if e.Detail != "" && e.Kind != "msg.stored" {
			it.Detail = e.Detail
		}
	}
	// A stored message answers its parent. A reply leaves it "replied"; an ack
	// leaves it "acknowledged", since nothing was sent to the sender. Neither
	// has an event of its own.
	if e.Kind == "msg.stored" && e.Parent != "" {
		answer := protocol.StateReplied
		if it.Type == protocol.TypeAck {
			answer = protocol.StateAcknowledged
		}
		if p := f.byMsg[e.Parent]; p != nil && stateRank[p.State] < stateRank[answer] {
			p.State = answer
		}
	}
}

// parseDetail reads "key=value key=value" as the gateway writes the detail of
// a stored message.
func parseDetail(s string) map[string]string {
	out := map[string]string{}
	for _, f := range strings.Fields(s) {
		if k, v, ok := strings.Cut(f, "="); ok {
			out[k] = v
		}
	}
	return out
}

// detailReason returns the value of reason= in an event detail. It is the
// last field and may be quoted and hold spaces, so it runs to the end.
func detailReason(detail string) string {
	_, rest, ok := strings.Cut(detail, "reason=")
	if !ok {
		return ""
	}
	rest = strings.TrimSpace(rest)
	if u, err := strconv.Unquote(rest); err == nil {
		return u
	}
	return strings.Trim(rest, `"`)
}

// messagesOf returns the message items that involve a session, newest first.
func (f *feed) messagesOf(sessionID string, limit int) []*feedItem {
	var out []*feedItem
	for i := len(f.items) - 1; i >= 0 && len(out) < limit; i-- {
		it := f.items[i]
		if it.isMessage() && (it.From == sessionID || it.To == sessionID) {
			out = append(out, it)
		}
	}
	return out
}

// ---- message bodies ----

// snippetsMsg is the answer to one batch of first-line reads: every body the
// Messages tab shows that was not read yet.
type snippetsMsg struct{ results []snippetMsg }

// snippetMsg is the answer to a request for the first line of a body.
type snippetMsg struct {
	id  string
	msg protocol.Message
	err error
}

// snippetsCmd asks the daemon for the bodies of one batch at once and answers
// with all of them. Owners can also read remote messages through the daemon's
// participant relay.
func (m Model) snippetsCmd(ids []string) tea.Cmd {
	src := m.src
	return func() tea.Msg {
		results := make([]snippetMsg, len(ids))
		var wg sync.WaitGroup
		for i, id := range ids {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ctx, cancel := context.WithTimeout(context.Background(), Timeout)
				defer cancel()
				msg, err := src.Message(ctx, id)
				results[i] = snippetMsg{id: id, msg: msg, err: err}
			}()
		}
		wg.Wait()
		return snippetsMsg{results: results}
	}
}

// wantSnippets starts the read of the bodies the Messages tab shows and that
// have none yet: the newest messages, as many as the screen is tall, in one
// batch. The next batch starts when this one has answered, so a tab with many
// messages settles one batch at a time, and the answer never blocks a redraw.
func (m *Model) wantSnippets() tea.Cmd {
	// The first lines show only on the Messages tab.
	if m.help || m.tab != messagesTab {
		return nil
	}
	for _, it := range m.feed.items {
		if it.Snip == snipLoading {
			return nil
		}
	}
	limit := max(m.height, 1)
	var ids []string
	for i := len(m.feed.items) - 1; i >= 0 && len(ids) < limit; i-- {
		it := m.feed.items[i]
		ownerRelay := m.snap.OwnerSession != ""
		if !it.isMessage() || it.Snip != snipNone || (!m.localEnd(it) && !ownerRelay) {
			continue
		}
		it.Snip = snipLoading
		ids = append(ids, it.MsgID)
	}
	if len(ids) == 0 {
		return nil
	}
	return m.snippetsCmd(ids)
}

// applySnippet keeps the first line of a body, or remembers that there is none.
func (m *Model) applySnippet(r snippetMsg) {
	m.setSnippet(r)
	m.rebuildSnippetRows()
}

// applySnippets keeps the first lines of one batch and builds the rows once.
func (m *Model) applySnippets(rs []snippetMsg) {
	for _, r := range rs {
		m.setSnippet(r)
	}
	m.rebuildSnippetRows()
}

func (m *Model) setSnippet(r snippetMsg) {
	it := m.feed.byMsg[r.id]
	if it == nil {
		return // the line was dropped from the feed
	}
	if r.err != nil {
		it.BodyError = bodyError(r.err)
		it.Snip = snipFailed
	} else {
		if r.msg.ConversationID != "" {
			it.ConversationID = r.msg.ConversationID
		}
		it.FromCTO = it.FromCTO || r.msg.FromCTO
		it.WorkerTask = r.msg.WorkerTask
		it.OwnerInstruction = sanitizeBody(r.msg.OwnerInstruction)
		it.Body = sanitizeBody(r.msg.Body)
		it.Snippet = firstLine(r.msg.Body)
		it.Snip = snipDone
	}
}

func (m *Model) rebuildSnippetRows() {
	if m.convLoaded {
		// The rows hold the newest line they saw, so a body that arrives
		// later needs the list built again.
		m.rebuildConversations()
	}
}

// firstLine returns the first line of a body, cleaned for one terminal line.
func firstLine(body string) string {
	line, _, _ := strings.Cut(sanitizeBody(body), "\n")
	line = strings.TrimSpace(line)
	if r := []rune(line); len(r) > maxSnippetRunes {
		line = string(r[:maxSnippetRunes-1]) + "…"
	}
	return line
}

// localSession tells whether a session runs on this machine.
func (m Model) localSession(id string) bool {
	if id == "" {
		return false
	}
	if m.snap.OwnerSession != "" && id == m.snap.OwnerSession {
		return true
	}
	a, ok := m.agentByID(id)
	return ok && a.NodeID == m.snap.NodeID
}

// localEnd tells whether this machine has a session at one end of a message,
// which is the only case where its body may be read here.
func (m Model) localEnd(it *feedItem) bool {
	return m.localSession(it.From) || m.localSession(it.To)
}

func (m Model) latestVisibleFeedIndex() int {
	for i := len(m.feed.items) - 1; i >= 0; i-- {
		it := m.feed.items[i]
		if it.Kind == "session.new" {
			continue
		}
		if m.tab == messagesTab && m.uiFilter != "" {
			text := strings.ToLower(strings.Join([]string{it.Kind, it.From, it.To, it.Detail, it.Snippet, it.Host, m.feedName(it.From), m.feedName(it.To)}, " "))
			if !strings.Contains(text, strings.ToLower(m.uiFilter)) {
				continue
			}
		}
		return i
	}
	return -1
}

// ---- names ----

// feedName is the name of a session in the feed: the session name alone, never
// the machine. The owner is "you".
func (m Model) feedName(id string) string {
	a, ok := m.agentByID(id)
	if !ok {
		return shortID(id)
	}
	if protocol.IsOwner(a.Harness) {
		return "you"
	}
	if n := strings.TrimSpace(a.Profile.Name); n != "" {
		if n == firstNonEmpty(a.Repo.Project, a.Profile.Project) {
			return m.agentProjectName(a)
		}
		return sanitize(n)
	}
	return shortID(id)
}
