package tui

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/niparis/agent-net/internal/protocol"
)

// messageConversation is one row of the list. The live feed and the gateway's
// stored list both fill it.
type messageConversation struct {
	id            string
	items         []int
	at            time.Time
	cto           bool
	event         bool
	worker        bool
	workerSession string
	workerOwner   string
	task          string
	// convID names the gateway conversation and stored says the gateway listed
	// it, so its messages are read from the store too.
	convID      string
	from        string
	to          string
	fromName    string
	toName      string
	count       int
	lastLine    string
	state       string
	typ         string
	lastMsgID   string
	stored      bool
	system      bool
	systemKind  systemKind
	recipient   string
	today       int
	fromHarness string
	toHarness   string
	ownerNamed  bool
	blocked     bool
	peakHour    int
	medianHour  int
	systemLines []string
}

// feedConversations groups the live feed into rows, in no order.
func (m Model) feedConversations() []messageConversation {
	groups := map[string]*messageConversation{}
	parentIDs := map[string]string{}
	workers := m.feedWorkers()
	for i, it := range m.feed.items {
		if !it.isMessage() {
			continue
		}
		workerSession, workerOwner, worker := workerPair(it.From, it.To, workers)
		id := ""
		system := false
		if worker {
			id = "worker:" + workerSession
		} else {
			// The gateway groups a conversation that involves agent-net by
			// its conversation id, both its notices and the replies to them,
			// and every other conversation by its pair. The feed must use the
			// same key or the two rows never merge.
			system = it.From == "agent-net" || it.To == "agent-net"
			if system {
				id = it.ConversationID
				if id == "" {
					id = parentIDs[it.Parent]
				}
				if id == "" {
					id = it.MsgID
				}
			} else {
				// A peer thread is one row per unordered pair, even when the
				// messages were stored under several conversation ids.
				id = messagePairID(it.From, it.To)
				if id == "" {
					id = it.ConversationID
				}
				if id == "" {
					id = parentIDs[it.Parent]
				}
				if id == "" {
					id = it.MsgID
				}
			}
		}
		parentIDs[it.MsgID] = id
		g := groups[id]
		if g == nil {
			g = &messageConversation{id: id, worker: worker, workerSession: workerSession, workerOwner: workerOwner}
			groups[id] = g
		}
		if it.ConversationID != "" && !strings.HasPrefix(id, "pair:") {
			g.convID = it.ConversationID
		}
		if g.from == "" {
			g.from, g.to = it.From, it.To
		}
		g.items = append(g.items, i)
		g.ownerNamed = g.ownerNamed || it.OwnerInstruction != ""
		g.blocked = g.blocked || reportsBlocked(it.Body)
		if g.task == "" && protocol.IsWorkerTask(protocol.Message{WorkerTask: it.WorkerTask, Type: it.Type, ParentID: it.Parent, Body: it.Body}) {
			g.task = sanitize(protocol.WorkerTaskSummary(it.Body))
		}
		if !workerNoticeLifecycle(it.Body) {
			g.count++
			activity := it.At
			if it.Updated.After(activity) {
				activity = it.Updated
			}
			if activity.After(g.at) {
				g.at = activity
			}
		}
		g.cto = g.cto || it.FromCTO
	}
	out := make([]messageConversation, 0, len(groups))
	for _, g := range groups {
		if g.count == 0 {
			// Only lifecycle notices: they do not make a row.
			continue
		}
		g.fromHarness, g.toHarness = m.partyHarness(g.from), m.partyHarness(g.to)
		if strings.HasPrefix(g.id, "pair:") {
			g.convID = g.id
		}
		g.systemKind, g.recipient, g.system = m.groupSystemKind(*g)
		out = append(out, *g)
	}
	return out
}

// feedWorkers maps a worker session to its owner. The snapshot has the live
// workers. The gateway deletes a worker's session record a few hours after the
// start, but the task brief its caller sent still says which session is the
// worker, so the feed can group its later notices too.
func (m Model) feedWorkers() map[string]string {
	workers := m.snapshotWorkers()
	for _, it := range m.feed.items {
		if !it.isMessage() {
			continue
		}
		if protocol.IsWorkerTask(protocol.Message{WorkerTask: it.WorkerTask, Type: it.Type, ParentID: it.Parent, Body: it.Body}) && it.To != "" {
			workers[it.To] = it.From
		}
	}
	return workers
}

// snapshotWorkers maps the worker sessions the machines report to their owners.
func (m Model) snapshotWorkers() map[string]string {
	workers := map[string]string{}
	for _, a := range m.snap.Agents {
		if a.Worker != nil {
			workers[a.SessionID] = a.Worker.Owner
		}
	}
	return workers
}

// workerPair finds a worker and its owner at the two ends of a conversation.
func workerPair(from, to string, workers map[string]string) (workerSession, workerOwner string, ok bool) {
	for _, pair := range [][2]string{{from, to}, {to, from}} {
		if owner, exists := workers[pair[0]]; exists && owner == pair[1] {
			return pair[0], pair[1], true
		}
	}
	return "", "", false
}

// selectedWorkerConversation tells whether the selection is a worker
// conversation, where the defect-found-later key applies.
func (m Model) selectedWorkerConversation() bool {
	row, ok := m.selectedConversation()
	return ok && row.worker && row.workerSession != ""
}

func messagePairID(from, to string) string {
	if from == "" || to == "" {
		return ""
	}
	if from > to {
		from, to = to, from
	}
	return "pair:" + from + "\x00" + to
}

// messageConversationRow is one thread in the list. Two lines: the names, the
// flags and the time on the first, the last line of text on the second. A
// system event is one line, since it has no thread behind it.
func (m Model) messageConversationRow(c messageConversation, w int, selected bool) []string {
	var lines []string
	if c.event {
		it := m.feed.items[c.items[0]]
		lines = []string{sDim.Render(clip("  "+m.clock(it.At)+" "+m.infoText(it), w))}
	} else {
		lead := "  "
		if selected {
			lead = lipglossAccent("▸") + " "
		}
		var head, preview string
		switch {
		case c.system:
			head, preview = m.systemConversationLine(c, w, lead), c.lastLine
		case c.worker:
			head, preview = m.workerConversationLine(c, w, lead), m.workerLastLine(c)
		default:
			head, preview = m.peerConversationLine(c, w, lead)
		}
		lines = []string{head, previewLine(preview, w)}
	}
	if selected {
		for i := range lines {
			lines[i] = selectedRow(lines[i])
		}
	}
	lines[0] = clip(lines[0], w)
	return lines
}

// previewLine is the second line of a thread row: the last line of text, set
// in under the names and cut to the row. It is a preview, so it may end in an
// ellipsis; the pane holds the whole text.
func previewLine(text string, w int) string {
	text = strings.Join(strings.Fields(text), " ")
	if text == "" {
		text = "no text yet"
	}
	return sDim.Render(clip(threadBodyIndent+text, w))
}

// workerLastLine is a worker thread's last line of text. A lifecycle or result
// notice reads as its summary, not as the marker that opens every notice.
func (m Model) workerLastLine(c messageConversation) string {
	text := c.lastLine
	for i := len(c.items) - 1; i >= 0; i-- {
		it := m.feedItemAt(c.items[i])
		if it == nil || it.Body == "" || workerNoticeLifecycle(it.Body) {
			continue
		}
		if line, ok := workerNoticeLine(it.Body); ok {
			return line
		}
		break
	}
	if strings.HasPrefix(strings.TrimSpace(text), workerNoticeMark) {
		for i := len(c.items) - 1; i >= 0; i-- {
			if it := m.feedItemAt(c.items[i]); it != nil {
				if line, ok := workerNoticeLine(it.Body); ok {
					return line
				}
			}
		}
		return "worker notice"
	}
	return text
}

// peerConversationLine is the first line of a peer thread, and the text its
// second line carries.
func (m Model) peerConversationLine(c messageConversation, w int, lead string) (string, string) {
	from, to := c.from, c.to
	fromName, toName := c.fromName, c.toName
	topic := c.lastLine
	cto, ownerNamed, blocked := c.cto, c.ownerNamed, c.blocked
	fromHarness, toHarness := c.fromHarness, c.toHarness
	// A body can arrive after the rows were built, so the newest one is read
	// again here.
	if len(c.items) > 0 {
		first := m.feed.items[c.items[0]]
		latest := m.feed.items[c.items[len(c.items)-1]]
		if from == "" {
			from = first.From
		}
		if to == "" {
			to = first.To
		}
		if topic == "" {
			topic = latest.Snippet
			if topic == "" {
				topic = m.missingMessageBody(latest)
			}
		}
		cto = cto || latest.FromCTO
		ownerNamed = ownerNamed || latest.OwnerInstruction != ""
		blocked = blocked || reportsBlocked(latest.Body)
	}
	fromName = m.partyName(from, fromName)
	fromTag := m.typeTag(from, fromHarness)
	if cto {
		fromName = m.ctoTitle()
	}
	toName = m.partyName(to, toName)
	toTag := m.typeTag(to, toHarness)
	if w <= 80 {
		fromName = ansi.Truncate(fromName, 20, "…")
		toName = ansi.Truncate(toName, 20, "…")
	}
	// The type tag stays after the cut, so "app" or "worker" is never lost.
	fromName += fromTag
	toName += toTag
	names := fromName + " ↔ " + toName
	ageText := threadAge(m.now().Sub(c.at), m.width > 80)
	count := c.messageCount()
	messageWord := "messages"
	if count == 1 {
		messageWord = "message"
	}
	suffix := fmt.Sprintf("%d %s · %s", count, messageWord, ageText)
	if w <= 80 {
		messageWord = "msgs"
		if count == 1 {
			messageWord = "msg"
		}
		suffix = fmt.Sprintf("%s · %d %s", ageText, count, messageWord)
	}
	state := m.threadState(c)
	if w > 80 && state != "" {
		suffix += " · " + state
	}
	if m.threadBurst(c) {
		if w > 80 {
			suffix += fmt.Sprintf(" · burst %d/h", max(c.peakHour, 20))
		} else {
			suffix = "⚡" + suffix
		}
	}
	if blocked {
		if w > 80 {
			suffix += " · blocked"
		} else {
			suffix = "!" + suffix
		}
	}
	marker := ""
	if ownerNamed {
		marker = lipglossAccent("you→ ")
	}
	if w <= 80 {
		marker += stateMark(state)
	}
	style := lipgloss.NewStyle().Foreground(roleText)
	if cto {
		style = lipgloss.NewStyle().Foreground(roleCTO)
	} else if state == "failed" || state == "timed out" {
		style = lipgloss.NewStyle().Foreground(roleError)
	} else if state == "waiting" || strings.HasPrefix(state, "gw ") {
		style = lipgloss.NewStyle().Foreground(roleWarning)
	}
	room := max(w-ansi.StringWidth(lead)-ansi.StringWidth(marker)-ansi.StringWidth(suffix)-1, 0)
	return lead + marker + padStyled(style.Render(clip(names, room)), room) + " " + sDim.Render(suffix), topic
}

// messageCount is the number of messages the row stands for. An older gateway
// sends no count.
func (c messageConversation) messageCount() int {
	if c.count == 0 {
		return len(c.items)
	}
	return c.count
}

// threadAge is how long ago a thread last moved, in the list's small form:
// minutes, then hours, then days. A thread a day old is not "30h0m".
func threadAge(age time.Duration, wide bool) string {
	if age < time.Minute {
		return "now"
	}
	var text string
	switch {
	case age < time.Hour:
		text = fmt.Sprintf("%dm", int(age.Minutes()))
	case age < 24*time.Hour:
		h, min := int(age.Hours()), int(age.Minutes())%60
		text = fmt.Sprintf("%dh", h)
		if min > 0 {
			text += fmt.Sprintf("%02dm", min)
		}
	default:
		text = fmt.Sprintf("%dd", int(age.Hours())/24)
	}
	if wide {
		text += " ago"
	}
	return text
}

// stateMark is the compact state at 80 columns, where the full word would
// crowd out the last line. The legend explains the marks.
func stateMark(state string) string {
	switch {
	case state == "waiting":
		return lipgloss.NewStyle().Foreground(roleWarning).Render("~ ")
	case state == "answered":
		return lipgloss.NewStyle().Foreground(roleGood).Render("✓ ")
	case state == "withdrawn":
		// A word, because the legend has no room for one more mark.
		return sDim.Render("withdrawn ")
	case strings.HasPrefix(state, "gw "):
		return lipgloss.NewStyle().Foreground(roleWarning).Render("gw ")
	case state == "held":
		return lipgloss.NewStyle().Foreground(roleWarning).Render("! ")
	case state == "failed":
		return lipgloss.NewStyle().Foreground(roleError).Render("! ")
	case state == "timed out":
		return lipgloss.NewStyle().Foreground(roleError).Render("⌛ ")
	}
	return ""
}

func (m Model) workerConversationLine(c messageConversation, w int, lead string) string {
	status := m.workerThreadStatus(c)
	statusStyle := workerStatusStyle(status)
	if status != "done" && status != "failed" && status != "blocked" && status != "timed out" && len(c.items) > 0 && c.typ == protocol.TypeRequest && c.state != protocol.StateReplied && c.state != protocol.StateAcknowledged && c.state != protocol.StateFailed && c.state != protocol.StateExpired {
		statusStyle = lipgloss.NewStyle().Foreground(roleWarning)
	}
	caller := m.partyName(c.workerOwner, c.fromName) + m.typeTag(c.workerOwner, c.fromHarness)
	workerName := m.conversationName(c.workerSession)
	if workerName == "ended session" {
		workerName = "worker"
	}
	content := caller + " → " + workerName
	task := firstNonEmpty(c.task, m.workerTaskLine(c.workerSession))
	if task != "" {
		content += ": " + task
	}
	count := c.messageCount()
	size := fmt.Sprintf("%d messages", count)
	switch {
	case w <= 80:
		size = fmt.Sprintf("%d", count)
	case count == 1:
		size = "1 message"
	}
	parts := []string{size}
	if harness := m.partyHarness(c.workerSession); harness != "" {
		parts = append(parts, harness)
	}
	if run := m.workerRunTime(c); run != "" {
		parts = append(parts, run)
	}
	if pr := m.workerPR(c); pr != "" {
		parts = append(parts, pr)
	}
	suffix := strings.Join(parts, " · ")
	var tail string
	if w <= 80 {
		// At 80 columns the status is the first thing after the name, so the
		// cut cannot take "done" away.
		tail = statusStyle.Render(status) + sDim.Render(" · "+suffix)
	} else {
		tail = sDim.Render(suffix + " · " + status)
	}
	room := max(w-ansi.StringWidth(lead)-ansi.StringWidth(tail)-1, 0)
	return lead + padStyled(lipgloss.NewStyle().Foreground(roleText).Render(clip(content, room)), room) + " " + tail
}

// workerRunTime is the run time the latest worker notice reported, or the time
// since the worker started when the notice is not in the feed.
func (m Model) workerRunTime(c messageConversation) string {
	for i := len(c.items) - 1; i >= 0; i-- {
		it := m.feedItemAt(c.items[i])
		if it == nil {
			continue
		}
		if run, ok := noticeField(it.Body, "run time: "); ok {
			return run
		}
	}
	if a, ok := m.agentByID(c.workerSession); ok && a.Worker != nil && a.Worker.StartedAt > 0 {
		d := m.now().Sub(time.Unix(a.Worker.StartedAt, 0))
		if d < 0 {
			d = 0
		}
		return shortDuration(d)
	}
	return ""
}

// shortDuration writes a run time in the list's small form.
func shortDuration(d time.Duration) string {
	if d < time.Minute {
		return "now"
	}
	d = d.Truncate(time.Minute)
	if d < time.Hour {
		return fmt.Sprintf("%d min", int(d.Minutes()))
	}
	h, min := int(d.Hours()), int(d.Minutes())%60
	if min == 0 {
		return fmt.Sprintf("%dh", h)
	}
	return fmt.Sprintf("%dh%02d", h, min)
}

// workerPR is the first PR named in the worker's task or notices.
func (m Model) workerPR(c messageConversation) string {
	texts := []string{c.task, c.lastLine}
	for _, i := range c.items {
		if it := m.feedItemAt(i); it != nil {
			texts = append(texts, it.Snippet, it.Body)
		}
	}
	for _, text := range texts {
		if u := prURLRE.FindString(text); u != "" {
			return "PR " + u[strings.LastIndex(u, "/")+1:]
		}
		if mm := prNumberRE.FindStringSubmatch(text); len(mm) > 1 {
			return "PR #" + mm[1]
		}
	}
	return ""
}

// systemConversationLine is one grouped system row: kind, recipient, and how
// many arrived today.
func (m Model) systemConversationLine(c messageConversation, w int, lead string) string {
	label := c.systemKind.label(true)
	if label == "" {
		label = "notices"
	}
	recipient := m.partyName(c.to, c.toName) + m.typeTag(c.to, c.toHarness)
	content := label + " → " + recipient
	count := c.today
	word := "today"
	if count == 0 {
		count = max(c.count, 1)
		word = "total"
	}
	suffix := fmt.Sprintf("%d %s", count, word)
	room := max(w-ansi.StringWidth(lead)-ansi.StringWidth(suffix)-1, 0)
	return lead + padStyled(lipgloss.NewStyle().Foreground(roleText).Render(clip(content, room)), room) + " " + sDim.Render(suffix)
}

// workerTaskLine is the first line of the task the worker was started with,
// cleaned and cut for the list. Empty when the machine did not store one.
func (m Model) workerTaskLine(session string) string {
	a, ok := m.agentByID(session)
	if !ok || a.Worker == nil {
		return ""
	}
	line := sanitize(a.Worker.Title)
	if line == "" {
		line = sanitize(a.Worker.Task)
	}
	if i := strings.Index(line, "\n"); i >= 0 {
		line = line[:i]
	}
	line = strings.TrimSpace(line)
	if r := []rune(line); len(r) > 80 {
		line = string(r[:79]) + "…"
	}
	return line
}

func (m Model) workerThreadStatus(c messageConversation) string {
	for i := len(c.items) - 1; i >= 0; i-- {
		body := m.feed.items[c.items[i]].Body
		if workerNoticeLifecycle(body) {
			continue
		}
		if status, ok := workerNoticeStatus(body); ok {
			return status
		}
	}
	switch c.state {
	case protocol.StateFailed:
		return "failed"
	case protocol.StateExpired:
		return "timed out"
	}
	if a, ok := m.agentByID(c.workerSession); ok {
		if a.Online {
			return "running"
		}
		return "ended"
	}
	if c.stored {
		return "ended"
	}
	return "unknown"
}

// workerNoticeMark opens every worker notice.
const workerNoticeMark = "[agent-net worker notice]"

// noticeField is the value of the first line of a body that starts with key.
func noticeField(body, key string) (string, bool) {
	for _, line := range strings.Split(body, "\n") {
		if value, ok := strings.CutPrefix(strings.TrimSpace(line), key); ok {
			return strings.TrimSpace(value), true
		}
	}
	return "", false
}

func workerNoticeStatus(body string) (string, bool) {
	if !strings.HasPrefix(strings.TrimSpace(body), workerNoticeMark) {
		return "", false
	}
	if status, ok := noticeField(body, "status: "); ok {
		return status, true
	}
	return "stopped", true
}

// workerNoticeLifecycle tells whether a worker notice is pure lifecycle: a
// start that is queued or has begun, or a start that never became a worker.
// The stored list hides these, and the thread draws them dim.
func workerNoticeLifecycle(body string) bool {
	status, ok := workerNoticeStatus(body)
	if !ok {
		return false
	}
	switch status {
	case "started", "queued", "not started":
		return true
	}
	return false
}

func (m Model) missingMessageBody(it *feedItem) string {
	if it.BodyError != "" {
		return "body unavailable: " + it.BodyError
	}
	switch it.Snip {
	case snipLoading:
		return "loading body"
	case snipFailed:
		return "body unavailable"
	case snipDone:
		return "empty message"
	default:
		if m.localEnd(it) || m.snap.OwnerSession != "" {
			return "loading body"
		}
		return "body unavailable here"
	}
}

func workerNoticeLine(body string) (string, bool) {
	status, ok := workerNoticeStatus(body)
	if !ok {
		return "", false
	}
	mark := "✓"
	if status != "done" {
		mark = "✗"
	}
	out := mark + " " + status
	if run, ok := noticeField(body, "run time: "); ok {
		out += " · " + run
	}
	for _, line := range strings.Split(body, "\n") {
		if strings.Contains(line, " files changed") || strings.Contains(line, " file changed") {
			return out + " · " + strings.Fields(line)[0] + " files", true
		}
	}
	return out, true
}
func (m Model) selectedConversationItem() *feedItem {
	row, ok := m.selectedConversation()
	if !ok || len(row.items) == 0 {
		return nil
	}
	if slices.Contains(row.items, m.feedCur) {
		return m.feedItemAt(m.feedCur)
	}
	return m.feedItemAt(row.items[0])
}
func (m Model) systemEventCount() int {
	n := 0
	for _, it := range m.feed.items {
		if !it.isMessage() {
			n++
		}
	}
	return n
}

func (m Model) conversationName(id string) string {
	// The reserved sender has no session record, but it has not ended.
	if id == "agent-net" {
		return id
	}
	if id == "" {
		return "ended session"
	}
	if m.snap.OwnerSession != "" && id == m.snap.OwnerSession {
		return "you"
	}
	a, ok := m.agentByID(id)
	if !ok {
		return "ended session"
	}
	if protocol.IsOwner(a.Harness) {
		return "you"
	}
	if strings.TrimSpace(a.Profile.Name) == "" {
		return "ended session"
	}
	name := m.feedName(id)
	if a.Worker != nil {
		if i := strings.LastIndex(name, "worker "); i >= 0 {
			return name[i:]
		}
	}
	return name
}
