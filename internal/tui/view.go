package tui

import (
	"fmt"
	"image/color"
	"sort"
	"strings"
	"time"
	"unicode"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/niparis/agent-net/internal/portmath"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/tui/palette"
)

// ---- styles ----
//
// Colours are adaptive: each has a value for dark and for light terminals.
// Everything also reads without colour: the selection has a marker, offline
// rows say "off", and the banner starts with "!".

var (
	sBold   = lipgloss.NewStyle().Bold(true)
	sDim    = lipgloss.NewStyle().Foreground(roleDim)
	sAccent = lipgloss.NewStyle().Foreground(roleAccent)
	sSel    = lipgloss.NewStyle().Foreground(roleBase).Background(roleAccent)
	sTitle  = lipgloss.NewStyle().Bold(true).Foreground(roleAccent)
	sBusy   = lipgloss.NewStyle().Foreground(roleGood)
	sIdle   = lipgloss.NewStyle().Foreground(roleDim)
	sBad    = lipgloss.NewStyle().Foreground(roleError)
	sBanner = lipgloss.NewStyle().Bold(true).Reverse(true).Foreground(roleError)
)

// blendColor moves a colour toward another by t (0 to 1), keeping the light
// and dark variants. It is used to fade a result line.
func blendColor(from, to color.Color, t float64) color.Color {
	a, ok1 := from.(palette.Adaptive)
	b, ok2 := to.(palette.Adaptive)
	if !ok1 || !ok2 {
		return to
	}
	return palette.Adaptive{Light: blendRGB(a.Light, b.Light, t), Dark: blendRGB(a.Dark, b.Dark, t)}
}

func blendRGB(a, b color.Color, t float64) color.Color {
	ar, ag, ab, _ := a.RGBA()
	br, bg, bb, _ := b.RGBA()
	mix := func(x, y uint32) uint8 { return uint8(portmath.Lerp(float64(x>>8), float64(y>>8), t) + 0.5) }
	return color.RGBA{R: mix(ar, br), G: mix(ag, bg), B: mix(ab, bb), A: 255}
}

// ---- text helpers ----

// sanitize makes a string from the network safe for one line of the terminal:
// no control characters (so no escape sequences), no line breaks, no
// characters that reorder text.
func sanitize(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\r' || r == '\t':
			return ' '
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r) && (r >= 0x200b && r <= 0x200f || r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069):
			return -1
		}
		return r
	}, s)
}

// sanitizeBody is sanitize for a message body: line breaks stay.
func sanitizeBody(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = sanitize(l)
	}
	return strings.Join(lines, "\n")
}

// cell fits s into exactly w columns: cut with an ellipsis, or padded.
func cell(s string, w int) string {
	if w <= 0 {
		return ""
	}
	s = sanitize(s)
	if ansi.StringWidth(s) > w {
		s = ansi.Truncate(s, w, "…")
	}
	if pad := w - ansi.StringWidth(s); pad > 0 {
		s += strings.Repeat(" ", pad)
	}
	return s
}

// clip cuts a line to w columns without padding.
func clip(s string, w int) string {
	if ansi.StringWidth(s) <= w {
		return s
	}
	return ansi.Truncate(s, w, "…")
}

func dashIfEmpty(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

// shortModel shortens a model name for the table: no provider, no "claude-"
// prefix. The detail pane has the full name.
func shortModel(s string) string {
	if i := strings.LastIndex(s, "/"); i >= 0 && i < len(s)-1 {
		s = s[i+1:]
	}
	return strings.TrimPrefix(s, "claude-")
}

func modeShort(mode string) string {
	switch mode {
	case protocol.ModeForeground:
		return "fg"
	case protocol.ModeBackground:
		return "bg"
	case protocol.ModeUnknown:
		return "?"
	}
	return "-" // an older daemon does not say
}

// modeMark is the one-cell mark before a session name in the Sessions table.
// A worker gets "⚙ " on every harness, so it reads apart from a lasting
// session at a glance. A lasting background session gets "◐ "; a foreground
// one, or one whose harness does not report its mode, gets nothing.
func modeMark(a protocol.AgentView) string {
	if a.Worker != nil {
		return "⚙ "
	}
	if a.Mode == protocol.ModeBackground {
		return "◐ "
	}
	return ""
}

// runText says how a session runs, for the detail pane's model row. It is
// empty when the harness does not report a mode, so the pane says nothing
// rather than guess.
func runText(a protocol.AgentView) string {
	if a.Worker != nil {
		// A worker is always started without a terminal, whatever an older
		// daemon reports.
		return "background (worker)"
	}
	switch a.Mode {
	case protocol.ModeForeground:
		return "terminal"
	case protocol.ModeBackground:
		switch a.Harness {
		case "claude":
			return "background (claude --bg)"
		case "codex":
			return "background (codex exec or app server)"
		case "pi":
			return "background (pi, no terminal)"
		}
		return "background"
	}
	return ""
}

// statusFull is the detail pane text for a status. It says in full what a
// background task means, where the STATUS cell has room for one word only.
func statusFull(s string) string {
	if s == protocol.StatusShell {
		return protocol.StatusText(s)
	}
	return statusShort(s)
}

// statusShort is the STATUS cell text. A session in StatusShell is idle with a
// background task, and the cell says so in a word that is not "shell".
func statusShort(s string) string {
	switch s {
	case protocol.StatusShell:
		return "bg task"
	case "idle", "busy", "exited", "replaced":
		return s
	case protocol.StatusDormant:
		return "dorm"
	case "":
		return "-"
	}
	return "?"
}

func statusStyle(s string) lipgloss.Style {
	switch s {
	case "busy":
		return sBusy
	case "idle":
		return sIdle
	case protocol.StatusShell:
		return sIdle
	}
	return sDim
}

// stateSymbol is the one mark at the end of a feed line. The help screen lists
// what each one means.
func stateSymbol(s string) string {
	switch s {
	case protocol.StateStored, protocol.StateDispatched:
		return "…"
	case protocol.StateDelivered:
		return "✓"
	case protocol.StateHeldBySession:
		return "!"
	case protocol.StateReplied, protocol.StateAcknowledged:
		return "↩"
	case protocol.StateFailed, protocol.StateExpired, "refused":
		return "✗"
	}
	return "?"
}

// clock formats a time for the screen: the hour and minute today, the day and
// month otherwise.
func (m Model) clock(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	t, now := t.In(m.loc), m.now().In(m.loc)
	if t.Year() == now.Year() && t.YearDay() == now.YearDay() {
		return t.Format("15:04")
	}
	return t.Format("02 Jan")
}

// shortID shortens a session ID for a line that has no room for 18 characters.
func shortID(id string) string {
	if len(id) > 10 {
		return id[:10]
	}
	return id
}

// ---- layout ----

// ---- machines ----

type machineRow struct {
	nodeID  string
	host    string
	version string
	online  bool
	// state is "asleep" or "silent" while the machine is offline for a reason
	// the gateway knows; since is when that state began (Unix seconds).
	state string
	since int64
	// harnesses: nil means the machine did not report (older agent-net).
	harnesses []protocol.HarnessInfo
	known     bool // from the node list; false when only agents told us
}

// machineRows lists the machines: the node list, plus machines that only show
// up in the agents (if the node list is missing).
func (m Model) machineRows() []machineRow {
	by := map[string]*machineRow{}
	var rows []*machineRow
	for _, n := range m.snap.Nodes {
		r := &machineRow{nodeID: n.NodeID, host: n.Hostname, version: n.Version, online: n.Online, state: n.DownState, since: n.DownSince, harnesses: n.Harnesses, known: true}
		by[n.NodeID] = r
		rows = append(rows, r)
	}
	for _, a := range m.snap.Agents {
		if a.Harness == "bot" {
			continue
		}
		r := by[a.NodeID]
		if r == nil {
			r = &machineRow{nodeID: a.NodeID, host: a.Hostname}
			by[a.NodeID] = r
			rows = append(rows, r)
		}
		if !r.known && a.Online {
			r.online = true
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if hi, hj := rows[i].nodeID == m.snap.NodeID, rows[j].nodeID == m.snap.NodeID; hi != hj {
			return hi // this machine first
		}
		a, b := strings.ToLower(rows[i].host), strings.ToLower(rows[j].host)
		if a != b {
			return a < b
		}
		return rows[i].nodeID < rows[j].nodeID
	})
	out := make([]machineRow, len(rows))
	for i, r := range rows {
		out[i] = *r
	}
	return out
}

// numberOf finds the version number in what `<program> --version` printed,
// such as "2.1.312 (Claude Code)" or "opencode v2.2.0": the first word that
// starts with a digit, after an optional "v".
func numberOf(s string) string {
	for _, f := range strings.Fields(s) {
		f = strings.TrimPrefix(f, "v")
		if f != "" && f[0] >= '0' && f[0] <= '9' {
			return f
		}
	}
	return ""
}

// ---- view ----

func section(title string, w int) string {
	head := title + " "
	rule := strings.Repeat("─", max(w-ansi.StringWidth(head), 0))
	return sBold.Render(head) + sDim.Render(rule)
}

func (m Model) bannerLine(w int) string {
	const tail = " Showing last data. Retrying."
	var s string
	switch m.problem {
	case ProblemDaemon:
		// The text says which socket; it is left out when the line is too narrow.
		s = "! Daemon not reachable (" + sanitize(socketOf(m.problemT)) + ")." + tail
		if ansi.StringWidth(s) > w {
			s = "! Daemon not reachable." + tail
		}
	case ProblemGateway:
		s = "! Gateway offline: the daemon cannot reach it." + tail
	case ProblemSlow:
		s = "! " + slowText + ". Showing last data."
	default:
		s = "! " + sanitize(m.problemT) + "." + tail
	}
	return sBanner.Render(cell(s, w))
}

// socketOf pulls the socket path out of "daemon not reachable (PATH)".
func socketOf(s string) string {
	if i := strings.Index(s, "("); i >= 0 {
		return strings.TrimSuffix(s[i+1:], ")")
	}
	return s
}

// stripStyles removes the colour codes from a line, so a whole-line style
// (reverse for the selection, faint for offline) is not cut by inner codes.
func stripStyles(s string) string { return ansi.Strip(s) }

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

// ---- detail ----

// projectName returns an owner's display name while preserving identity for actions.
func (m Model) projectName(identity string) string {
	if identity == "*" {
		return "all projects"
	}
	for _, p := range m.snap.Projects {
		if p.Name == identity && p.DisplayName != "" {
			return sanitize(p.DisplayName)
		}
	}
	for _, a := range m.snap.Agents {
		if firstNonEmpty(a.Repo.Project, a.Profile.Project) == identity && a.ProjectDisplayName != "" {
			return sanitize(a.ProjectDisplayName)
		}
	}
	return sanitize(identity)
}
func (m Model) agentProjectName(a protocol.AgentView) string {
	if a.ProjectDisplayName != "" {
		return sanitize(a.ProjectDisplayName)
	}
	return m.projectName(firstNonEmpty(a.Repo.Project, a.Profile.Project))
}

// projectSource says where the project of a session is known from: registered
// (someone added it with agent-net projects add), seen (a session ran there)
// or both. It is empty when the project list has no entry for the session's
// repository on its machine, or the gateway is too old to say.
func (m Model) projectSource(a protocol.AgentView) string {
	root := firstNonEmpty(a.Repo.Root, a.Cwd)
	for _, p := range m.snap.Projects {
		if p.NodeID == a.NodeID && p.Path == root {
			if p.Source == "" {
				return protocol.SourceSeen
			}
			return sanitize(p.Source)
		}
	}
	return ""
}

// sourceText says in words where the project of a session is known from.
func sourceText(src string) string {
	switch src {
	case protocol.SourceSeen:
		return "seen in a session"
	case protocol.SourceRegistered:
		return "registered"
	case protocol.SourceBoth:
		return "seen in a session and registered"
	}
	return sanitize(src)
}

// sessionMessageLine describes one message of a session: time, direction, the
// other end, type and state.
func (m Model) sessionMessageLine(self string, it *feedItem) string {
	arrow, peer := "->", it.To
	if it.To == self {
		arrow, peer = "<-", it.From
	}
	return fmt.Sprintf("%s  %s %s  %s  %s", m.clock(it.At), arrow, m.who(peer), dashIfEmpty(it.Type), it.State)
}

// who names a session for a message line: its name and machine, or its ID
// when the session is gone.
func (m Model) who(id string) string {
	if id == "" {
		return "?"
	}
	if a, ok := m.agentByID(id); ok {
		if protocol.IsOwner(a.Harness) {
			return dashIfEmpty(a.Profile.Name) // already "you (on host)"
		}
		return fmt.Sprintf("%s (%s)", dashIfEmpty(m.feedName(id)), m.nodeName(a.NodeID, a.Hostname))
	}
	return shortID(id)
}

// ---- feed ----

// feedWindow returns the first drawn line to show: the newest lines fill the
// pane, unless the cursor (feed focus) is further back.
func (m Model) feedWindow(rows int) int {
	n := len(m.feedVisible())
	top := max(n-rows, 0)
	if m.focus == focusFeed {
		if pos := m.feedPos(); pos >= 0 && pos < top {
			top = pos
		}
	}
	return top
}

func (m Model) feedLines(w, n int) []string {
	var out []string
	vis := m.feedVisible()
	switch {
	case len(m.feed.items) == 0:
		out = append(out, sDim.Render("  no messages yet"))
	case len(vis) == 0:
		out = append(out, sDim.Render("  no messages shown (l shows the session and worker events)"))
	default:
		dup := m.duplicateFeedNames()
		top := m.feedWindow(n)
		for p := top; p < len(vis) && len(out) < n; p++ {
			// A reply hangs under its parent only when the parent is the line
			// drawn just above it, not when the window starts at the reply.
			under := p > top && vis[p-1] == vis[p]-1 &&
				m.feed.items[vis[p]].Parent != "" && m.feed.items[vis[p]-1].MsgID == m.feed.items[vis[p]].Parent
			out = append(out, m.feedLine(vis[p], w, dup, under))
		}
	}
	for len(out) < n {
		out = append(out, "")
	}
	return out
}

// feedLine draws one line: the time, both names, the type, the first line of
// the body when this machine may read it, and one state mark.
func (m Model) feedLine(i, w int, dup map[string]bool, under bool) string {
	it := m.feed.items[i]
	lead := "  "
	selected := m.focus == focusFeed && i == m.feedCur
	if selected {
		lead = lipgloss.NewStyle().Foreground(roleAccent).Render("▸") + " "
	}
	if under {
		lead += " └ "
	}
	at := cell(m.clock(it.At), 6)
	var line string
	if it.isMessage() {
		line = m.messageLine(it, lead, at, w, dup)
	} else {
		text := clip(m.infoText(it), max(w-ansi.StringWidth(lead)-6-1, 0))
		line = lead + at + " " + text
		if m.quietEvent(it) && !selected {
			line = sDim.Render(line)
		}
	}
	if selected {
		return selectedRow(clip(line, w))
	}
	return clip(line, w)
}

// messageLine lays out one message: names first, then the type, the quoted
// first line of the body and the state mark at the right edge.
func messageState(state string) string {
	symbol := stateSymbol(state)
	switch state {
	case protocol.StateDelivered:
		return sBusy.Render(symbol)
	case protocol.StateHeldBySession:
		return lipgloss.NewStyle().Foreground(roleWarning).Render(symbol)
	case protocol.StateReplied, protocol.StateAcknowledged:
		return lipgloss.NewStyle().Foreground(roleAccent).Render(symbol)
	case protocol.StateFailed, protocol.StateExpired, "refused":
		return sBad.Render(symbol)
	default:
		return sDim.Render(symbol)
	}
}

func (m Model) messageLine(it *feedItem, lead, at string, w int, dup map[string]bool) string {
	const typeW = 12
	from, to := m.feedDisplayName(it.From, dup), m.feedDisplayName(it.To, dup)
	if it.FromCTO {
		from = m.ctoTitle()
	}
	fromCell := func(width int) string {
		name := cell(from, width)
		if it.FromCTO {
			return lipgloss.NewStyle().Foreground(roleCTO).Render(name)
		}
		return name
	}
	fixed := ansi.StringWidth(lead) + 6 + 1 + 4 + 2 + typeW + 2 + 2 + 1
	room := w - fixed
	if room < 6 {
		return lead + sDim.Render(at) + " " + fromCell(8) + sDim.Render(" -> ") + cell(to, 8) + " " + messageState(it.State)
	}
	budget := room
	if room > 14 {
		budget = min(room-8, max(room*3/5, 12))
	}
	fw, tw := fitNames(from, to, budget)
	prefix := lead + sDim.Render(at) + " " + fromCell(fw) + sDim.Render(" -> ") + cell(to, tw) + "  " + sDim.Render(cell(dashIfEmpty(it.Type), typeW)) + "  "
	room = w - ansi.StringWidth(prefix) - 3
	if it.Snippet != "" && room >= 4 {
		snippet := clip(`"`+it.Snippet+`"`, room)
		if it.FromCTO {
			snippet = lipgloss.NewStyle().Foreground(roleCTO).Render(snippet)
		}
		prefix += snippet
	}
	if pad := w - ansi.StringWidth(prefix) - 1; pad > 0 {
		prefix += strings.Repeat(" ", pad)
	}
	return prefix + messageState(it.State)
}

// fitNames splits the room for two names, giving the longer one what the
// shorter one does not use.
func fitNames(a, b string, budget int) (int, int) {
	aw, bw := ansi.StringWidth(a), ansi.StringWidth(b)
	if aw+bw <= budget {
		return aw, bw
	}
	half := budget / 2
	if aw <= half {
		return aw, budget - aw
	}
	if bw <= half {
		return budget - bw, bw
	}
	return half, budget - half
}

// quietEvent tells whether an event is drawn dim: session and worker lines are
// background news, not messages.
func (m Model) quietEvent(it *feedItem) bool {
	switch it.Kind {
	case "session.new", "worker.started", "worker.stopped", "worker.refused":
		return true
	}
	return false
}

// infoText describes an event that is not a message.
func (m Model) infoText(it *feedItem) string {
	host := dashIfEmpty(it.Host)
	switch it.Kind {
	case "node.connected":
		return sanitize(host) + " connected"
	case "node.disconnected":
		return sanitize(host) + " disconnected"
	case "node.enrolled":
		return "machine " + sanitize(it.Detail) + " joined"
	case "session.connected", "session.disconnected":
		return m.conversationName(it.Session) + " " + strings.TrimPrefix(it.Kind, "session.")
	case "session.lost":
		reason := detailReason(it.Detail)
		if reason == "" {
			return m.conversationName(it.Session) + " went offline"
		}
		return m.conversationName(it.Session) + " went offline: " + sanitize(reason)
	case "session.new":
		d := parseDetail(it.Detail)
		return fmt.Sprintf("new session %s (%s) on %s", sanitize(dashIfEmpty(d["name"])), sanitize(dashIfEmpty(d["harness"])), sanitize(host))
	case "msg.refused":
		return "send refused from " + m.feedName(it.From) + ": " + sanitize(it.Detail)
	case "worker.started":
		d := parseDetail(it.Detail)
		return fmt.Sprintf("worker started: %s %s in %s for %s", m.feedName(it.Session), sanitize(dashIfEmpty(d["harness"])),
			dashIfEmpty(m.projectName(d["project"])), m.feedName(d["owner"]))
	case "worker.stopped":
		d := parseDetail(it.Detail)
		return fmt.Sprintf("worker stopped: %s (%s)", m.feedName(it.Session), sanitize(strings.ReplaceAll(dashIfEmpty(d["reason"]), "_", " ")))
	case "worker.refused":
		d := parseDetail(it.Detail)
		return fmt.Sprintf("worker refused in %s: %s", dashIfEmpty(m.projectName(d["project"])), sanitize(detailReason(it.Detail)))
	}
	return sanitize(it.Kind)
}

// ---- message body ----

func (m Model) messageView(w, rows int) []string {
	o := m.open
	out := []string{section("Message "+sanitize(o.id), w)}
	body := func(lines ...string) {
		for _, l := range lines {
			out = append(out, clip(l, w))
		}
	}
	it := m.feed.byMsg[o.id]
	if it != nil {
		body(fmt.Sprintf("  %s -> %s   %s   %s   %s", m.who(it.From), m.who(it.To), dashIfEmpty(it.Type), it.State, m.clock(it.At)))
		if (it.State == protocol.StateDispatched || it.State == protocol.StateHeldBySession) && it.Detail != "" {
			for _, line := range wrap(sanitize(it.Detail), max(w-4, 8)) {
				body("  " + line)
			}
		}
	}
	switch {
	case o.loading:
		body(sDim.Render("  fetching..."))
	case o.err != "":
		for _, l := range wrap(o.err, w-4) {
			body("  " + sBad.Render(l))
		}
	default:
		body(sDim.Render(fmt.Sprintf("  sent %s, conversation %s, hop %d", m.displayTime(o.msg.CreatedAt.Unix()).Format("2006-01-02 15:04:05"),
			sanitize(o.msg.ConversationID), o.msg.Hop)))
		var lines []string
		for _, l := range strings.Split(sanitizeBody(o.msg.Body), "\n") {
			lines = append(lines, wrap(l, w-4)...)
		}
		room := max(rows-len(out), 1)
		start := min(o.scroll, max(len(lines)-room, 0))
		for i := start; i < len(lines) && i < start+room; i++ {
			body("  " + lines[i])
		}
		if len(lines) > room {
			out[len(out)-1] = clip(out[len(out)-1], w)
		}
	}
	for len(out) < rows {
		out = append(out, "")
	}
	return out[:rows]
}

// wrap breaks a line at spaces to fit w columns; a word longer than w is cut.
func wrap(s string, w int) []string {
	if w < 8 {
		w = 8
	}
	if s == "" {
		return []string{""}
	}
	var out []string
	cur := ""
	flush := func() {
		out = append(out, cur)
		cur = ""
	}
	for _, word := range strings.Split(s, " ") {
		for ansi.StringWidth(word) > w {
			if cur != "" {
				flush()
			}
			out = append(out, ansi.Truncate(word, w, ""))
			word = ansi.TruncateLeft(word, w, "")
		}
		switch {
		case cur == "":
			cur = word
		case ansi.StringWidth(cur)+1+ansi.StringWidth(word) <= w:
			cur += " " + word
		default:
			flush()
			cur = word
		}
	}
	if cur != "" || len(out) == 0 {
		flush()
	}
	return out
}

// ---- help ----

func (m Model) partialLine(w int) string {
	names := make([]string, 0, len(m.snap.FailedCalls))
	for _, method := range m.snap.FailedCalls {
		name := strings.ReplaceAll(method, "_", " ")
		if method == protocol.OpNodes {
			name = "machines list"
		}
		names = append(names, name)
	}
	return sDim.Render(cell(strings.Join(names, ", ")+" slow or unavailable", w))
}

// ago is a short age: seconds, minutes or hours.
func ago(d interface{ Seconds() float64 }) string {
	s := int(d.Seconds())
	switch {
	case s < 60:
		return fmt.Sprintf("%ds", max(s, 0))
	case s < 3600:
		return fmt.Sprintf("%dm", s/60)
	}
	return fmt.Sprintf("%dh", s/3600)
}

// orStr is s cleaned for the screen, or d when s is blank.
func orStr(s, d string) string {
	if strings.TrimSpace(s) == "" {
		return d
	}
	return sanitize(s)
}
