package tui

import (
	"fmt"
	"image/color"
	"regexp"
	"sort"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/niparis/agent-net/internal/protocol"
)

// threadMsg is one message of the open conversation as the pane draws it. The
// stored page and the live feed both turn into this, so one renderer owns the
// look of a message.
type threadMsg struct {
	id               string
	parent           string
	from             string
	state            string
	workerSession    string
	fromCTO          bool
	ownerInstruction string
	at               time.Time
	body             string
	// bodyMissing marks a body that is a placeholder such as "loading body",
	// which a reply must not quote.
	bodyMissing bool
	selected    bool
}

// threadBodyIndent puts a body under its header: two columns for the marker
// the header may carry, two more to set the body in.
const threadBodyIndent = "    "

// senderPalette is the colour set for senders in one thread. It uses only
// theme tokens that read on a light and on a dark terminal. The CTO keeps its
// own colour, and error or warning colours stay out: they mean trouble.
var senderPalette = []color.Color{roleAccent, roleMature, roleGood, roleWarning}

// senderColours gives each sender in a thread one colour for the whole thread.
// Senders are taken in id order, not in the order messages arrive, so a
// message that loads late never changes a colour already on screen.
func senderColours(msgs []threadMsg) map[string]color.Color {
	ids := map[string]bool{}
	for _, msg := range msgs {
		if !msg.fromCTO {
			ids[msg.from] = true
		}
	}
	sorted := make([]string, 0, len(ids))
	for id := range ids {
		sorted = append(sorted, id)
	}
	sort.Strings(sorted)
	out := make(map[string]color.Color, len(sorted))
	for i, id := range sorted {
		out[id] = senderPalette[i%len(senderPalette)]
	}
	return out
}

// threadLines draws the messages of one conversation, oldest first. Each has
// a header (day, time, sender), a dim line of the replied-to message and the
// links it names, and the body set in under the header. A blank line separates
// messages, and a rule names the day when it changes.
func (m Model) threadLines(msgs []threadMsg, w int) []string {
	colours := senderColours(msgs)
	byID := map[string]threadMsg{}
	for _, msg := range msgs {
		if msg.id != "" {
			byID[msg.id] = msg
		}
	}
	bodyW := max(w-len(threadBodyIndent), 8)
	var out []string
	for i, msg := range msgs {
		if i > 0 {
			out = append(out, "")
			if !m.sameDay(msgs[i-1].at, msg.at) {
				out = append(out, m.dateRule(msg.at, w))
			}
		}
		out = append(out, m.messageHeader(msg, colours))
		indented := func(style lipgloss.Style, text string) {
			for _, line := range wrap(text, bodyW) {
				out = append(out, threadBodyIndent+style.Render(line))
			}
		}
		if msg.ownerInstruction != "" {
			indented(sDim, "Your instruction: "+msg.ownerInstruction)
		}
		if msg.parent != "" {
			indented(sDim, m.replyMarker(msg.parent, byID, bodyW))
		}
		if links := messageLinks(msg); len(links) > 0 {
			indented(sDim, strings.Join(links, " · "))
		}
		out = append(out, m.messageBody(msg.body, bodyW)...)
	}
	return out
}

// messageHeader is the day and time, then the sender in the thread's colour
// for that sender. The marker keeps the selected message findable.
func (m Model) messageHeader(msg threadMsg, colours map[string]color.Color) string {
	sender := m.conversationName(msg.from)
	if sender == "ended session" && msg.workerSession != "" && msg.from == msg.workerSession {
		sender = "ended worker"
	}
	senderColour := colours[msg.from]
	if msg.fromCTO {
		sender, senderColour = m.ctoTitle(), roleCTO
	}
	if senderColour == nil {
		senderColour = roleText
	}
	lead := "  "
	if msg.selected {
		lead = lipglossAccent("▸ ")
	}
	marker := ""
	if msg.ownerInstruction != "" {
		marker = lipglossAccent("you→ ")
	}
	state := ""
	if msg.state == protocol.StateWithdrawn {
		state = sDim.Render(" · withdrawn")
	}
	id := ""
	if msg.id != "" {
		id = sDim.Render(" · " + msg.id)
	}
	return lead + sDim.Render(m.messageStamp(msg.at)+"  ") + marker +
		lipgloss.NewStyle().Foreground(senderColour).Bold(true).Render(sender) + state + id
}

// messageStamp is the day and time of a header. The day is always there, so a
// header reads on its own when the pane is scrolled away from its rule.
func (m Model) messageStamp(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.In(m.loc).Format("02 Jan 15:04")
}

// dateRule is the line that names a new day. It carries the year only when
// the day is not in the current year.
func (m Model) dateRule(t time.Time, w int) string {
	t, now := t.In(m.loc), m.now().In(m.loc)
	layout := "Mon 02 Jan"
	if t.Year() != now.Year() {
		layout = "Mon 02 Jan 2006"
	}
	// Set in two columns, where the headers start, so the left edge lines up.
	label := "  ── " + t.Format(layout) + " "
	return sDim.Render(label + strings.Repeat("─", max(w-lipgloss.Width(label), 2)))
}

// replyMarker names what a reply answers: the sender and the first words of
// the message when the thread holds it, otherwise its id. It is one line: the
// quoted words are cut at a word to fit, and the pane has the whole message.
func (m Model) replyMarker(parent string, byID map[string]threadMsg, w int) string {
	p, ok := byID[parent]
	if !ok {
		return "re: " + parent
	}
	who := m.conversationName(p.from)
	if p.fromCTO {
		who = m.ctoTitle()
	}
	if p.bodyMissing {
		return "re: " + who
	}
	lead := "re: " + who + " · "
	return lead + firstWords(p.body, max(w-lipgloss.Width(lead), 12))
}

// firstWords is the start of a body on one line, cut at a word.
func firstWords(body string, limit int) string {
	line := strings.Join(strings.Fields(body), " ")
	r := []rune(line)
	if len(r) <= limit {
		return line
	}
	cut := string(r[:limit])
	if i := strings.LastIndex(cut, " "); i > limit/2 {
		cut = cut[:i]
	}
	return cut + "…"
}

// messageLinks is the PRs, changes and asks the body names, cut short, so the
// body does not have to carry them as noise. A body that names none has no line.
func messageLinks(msg threadMsg) []string {
	var out []string
	for _, link := range linksIn(msg.body) {
		if len(link) > 52 {
			link = link[:51] + "…"
		}
		out = append(out, link)
	}
	return out
}

// messageBody wraps a body at the pane width and sets it under its header.
// No line is cut with an ellipsis: the pane scrolls instead.
func (m Model) messageBody(body string, w int) []string {
	if text, ok := workerNoticeLine(body); ok {
		style := sBad
		switch {
		case workerNoticeLifecycle(body):
			style = sDim
		case strings.Contains(text, "✓ done"):
			style = sBusy
		}
		var out []string
		for _, line := range wrap(text, w) {
			out = append(out, threadBodyIndent+style.Render(line))
		}
		return out
	}
	if body == "" {
		return []string{threadBodyIndent + sDim.Render(clip("empty message", w))}
	}
	bodyStyle := lipgloss.NewStyle().Foreground(roleText)
	var out []string
	for _, line := range strings.Split(body, "\n") {
		for _, wrapped := range wrap(line, w) {
			out = append(out, threadBodyIndent+bodyStyle.Render(wrapped))
		}
	}
	return out
}

// threadParticipants is the conversation panel's heading: who is in the
// thread and what kind each side is.
func (m Model) threadParticipants(c messageConversation) string {
	if c.event {
		return ""
	}
	if c.system {
		return c.systemKind.label(true) + " → " + m.partyName(c.to, c.toName) + m.typeTag(c.to, c.toHarness)
	}
	from := m.partyName(c.from, c.fromName) + m.typeTag(c.from, c.fromHarness)
	to := m.partyName(c.to, c.toName) + m.typeTag(c.to, c.toHarness)
	base := from + " ↔ " + to
	if c.worker {
		if task := firstNonEmpty(c.task, m.workerTaskLine(c.workerSession)); task != "" {
			base += " · " + task
		}
	}
	var flags []string
	if c.ownerNamed {
		flags = append(flags, "owner")
	}
	if c.blocked {
		flags = append(flags, "blocked")
	}
	if m.threadBurst(c) {
		flags = append(flags, fmt.Sprintf("burst %d/h", max(c.peakHour, 20)))
	}
	if len(flags) > 0 {
		base += " · " + strings.Join(flags, " · ")
	}
	return base
}

var (
	changeLinkRE = regexp.MustCompile(`\bch_[0-9a-f]{8,}\b`)
	askLinkRE    = regexp.MustCompile(`\bi_[0-9a-f]{8,}\b`)
	prURLRE      = regexp.MustCompile(`https?://github\.com/[^\s/]+/[^\s/]+/pull/\d+`)
	prNumberRE   = regexp.MustCompile(`(?i)\bPR\s*#?(\d+)\b`)
)

// threadLinks finds the PRs, changes and asks named in a thread's bodies.
// The gateway sends the last line and the task; the feed and an opened
// conversation add the full bodies.
func (m Model) threadLinks(c messageConversation) []string {
	var texts []string
	texts = append(texts, c.lastLine, c.task)
	for _, i := range c.items {
		if it := m.feedItemAt(i); it != nil {
			texts = append(texts, it.Snippet, it.Body)
		}
	}
	if d, ok := m.convDetail[c.convID]; ok {
		for _, msg := range d.msgs {
			texts = append(texts, msg.Body)
		}
	}
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		if s == "" || seen[s] || len(out) >= 6 {
			return
		}
		seen[s] = true
		out = append(out, s)
	}
	for _, text := range texts {
		for _, link := range linksIn(text) {
			add(link)
		}
	}
	return out
}

// linksIn finds the PRs, changes and asks one text names, in the order the
// thread header lists them: PR URLs, changes, asks, then bare PR numbers.
func linksIn(text string) []string {
	var out []string
	out = append(out, prURLRE.FindAllString(text, -1)...)
	out = append(out, changeLinkRE.FindAllString(text, -1)...)
	for _, id := range askLinkRE.FindAllString(text, -1) {
		out = append(out, "ask "+id)
	}
	for _, m := range prNumberRE.FindAllStringSubmatch(text, -1) {
		out = append(out, "PR #"+m[1])
	}
	return out
}

// threadLinkJump names the selected thread's PRs, changes and asks. A PR URL
// has no open action in the TUI, so every link is named in the notice.
func (m Model) threadLinkJump() (Model, tea.Cmd) {
	row, ok := m.selectedConversation()
	if !ok {
		return m, nil
	}
	links := m.threadLinks(row)
	if len(links) == 0 {
		m.fail("This thread names no PR, change or ask.")
		return m, nil
	}
	m.fail("Links: " + strings.Join(links, " · "))
	return m, nil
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
