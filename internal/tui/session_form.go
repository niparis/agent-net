package tui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/niparis/agent-net/internal/operator"
	"github.com/niparis/agent-net/internal/protocol"
)

// The "New session" form of the Sessions tab and the Graph card. It starts an
// owner session, not a worker: project, harness, model, a fixed project folder
// and an optional first message. See docs/design/start-sessions.md.
//
// The form never reads the disk. A typed path is checked by the daemon on the
// machine that starts the session, which answers needs_create or needs_trust
// when it needs the owner's yes, and refuses a path it cannot use.

type sessionFormField int

const (
	sProject sessionFormField = iota
	sHarness
	sModel
	sFolder
	sBranch
	sFirstMessage
	sFields
)

var sessionFieldLabels = [sFields]string{"Project", "Harness", "Model", "Folder", "Branch", "First message"}

// sessionHarnessOrder is the fixed order of the Harness switch. A machine may
// report only some of them; the form skips the rest.
var sessionHarnessOrder = []string{"claude", "codex", "opencode", "pi", "agy"}

// sessionValueCol is the column where a value starts: two markers and the
// label column. The lines under First message line up with it.
const sessionValueCol = 17

type sessionForm struct {
	in  [sFields]textinput.Model
	cur sessionFormField
	// folder is protocol.FolderProject or protocol.FolderWorktree. Branch is
	// shown and sent only for a worktree.
	folder string
	// busy is the one-line reason the folder is not offered first, empty when
	// no live session works in the project folder.
	busy string
	// What the form was filled from.
	nodeID   string // the machine of the selected row or node
	hostname string
	path     string
	// initialProject is the project value the form opened with; the note
	// shows the selected folder only while the field still names that project.
	initialProject string
	err            string
}

func newSessionForm() sessionForm {
	var f sessionForm
	for i := range f.in {
		t := newTextInput()
		t.Prompt = ""
		t.CharLimit = 4000
		t.SetVirtualCursor(false)
		f.in[i] = t
	}
	f.folder = protocol.FolderProject
	f.in[sFirstMessage].Focus()
	f.cur = sFirstMessage
	return f
}

func (f sessionForm) value(i sessionFormField) string { return strings.TrimSpace(f.in[i].Value()) }

// sessionHarnessChoices are the harnesses the form's machine reports, in the
// fixed order of sessionHarnessOrder. A node that never reported a list (an
// older daemon) offers every harness this version can start.
func (m Model) sessionHarnessChoices(f sessionForm) []string {
	node := m.sessionFormNode(f)
	out := make([]string, 0, len(sessionHarnessOrder))
	if node == nil || node.Harnesses == nil {
		return append(out, sessionHarnessOrder...)
	}
	installed := map[string]bool{}
	for _, hi := range node.Harnesses {
		installed[hi.Name] = true
	}
	for _, h := range sessionHarnessOrder {
		if installed[h] {
			out = append(out, h)
		}
	}
	return out
}

// sessionModelChoices are the models the form's machine reports for the
// focused harness. The first choice is always the harness default, empty.
func (m Model) sessionModelChoices(f sessionForm) []string {
	out := []string{""}
	harness := f.value(sHarness)
	node := m.sessionFormNode(f)
	if harness == "" || node == nil {
		return out
	}
	seen := map[string]bool{"": true}
	for _, hi := range node.Harnesses {
		if hi.Name != harness {
			continue
		}
		for _, mod := range hi.Models {
			if !seen[mod] {
				seen[mod] = true
				out = append(out, mod)
			}
		}
	}
	return out
}

// cycleChoice returns the choice after cur by delta, wrapping around. A value
// that is not in the list moves to the first choice going right and the last
// going left.
func cycleChoice(choices []string, cur string, delta int) string {
	if len(choices) == 0 {
		return cur
	}
	i := -1
	for j, c := range choices {
		if c == cur {
			i = j
			break
		}
	}
	if i < 0 {
		if delta > 0 {
			return choices[0]
		}
		return choices[len(choices)-1]
	}
	return choices[(i+delta+len(choices))%len(choices)]
}

// cycleSessionHarness moves the Harness switch and resets Model to the new
// harness's default, because a model of the old harness usually does not run
// there.
func (m *Model) cycleSessionHarness(delta int) {
	f := &m.sform
	cur := f.value(sHarness)
	next := cycleChoice(m.sessionHarnessChoices(*f), cur, delta)
	if next == cur {
		return
	}
	f.in[sHarness].SetValue(next)
	f.in[sHarness].CursorEnd()
	f.in[sModel].SetValue("")
	f.in[sModel].CursorEnd()
	f.err = ""
}

// cycleSessionModel moves the Model switch between the harness default and the
// models the machine reports for that harness.
func (m *Model) cycleSessionModel(delta int) {
	f := &m.sform
	next := cycleChoice(m.sessionModelChoices(*f), f.value(sModel), delta)
	f.in[sModel].SetValue(next)
	f.in[sModel].CursorEnd()
	f.err = ""
}

// worktree tells whether the form starts in a new git worktree.
func (f sessionForm) worktree() bool { return f.folder == protocol.FolderWorktree }

// folderLabel is the switch value shown on the Folder line.
func (f sessionForm) folderLabel() string {
	if f.worktree() {
		return "new worktree"
	}
	return "project folder"
}

// sessionSwitchLabel is the value of a choice field: the value itself, or the
// name of the choice an empty value stands for.
func sessionSwitchLabel(value, empty string) string {
	if value == "" {
		return empty
	}
	return value
}

func (f *sessionForm) focus(to sessionFormField) tea.Cmd {
	f.in[f.cur].Blur()
	f.cur = to
	f.in[f.cur].CursorEnd()
	return f.in[f.cur].Focus()
}

// stepField is the field Tab (delta 1) or up (delta -1) moves to from cur. The
// order holds Branch only for a worktree. A focus left on Branch by a switch to
// the project folder moves on to the field after or before its place.
func (f sessionForm) stepField(cur sessionFormField, delta int) sessionFormField {
	order := []sessionFormField{sProject, sHarness, sModel, sFolder}
	if f.worktree() {
		order = append(order, sBranch)
	}
	order = append(order, sFirstMessage)
	i := slices.Index(order, cur)
	if i < 0 {
		if delta > 0 {
			return sFirstMessage
		}
		return sFolder
	}
	return order[min(max(i+delta, 0), len(order)-1)]
}

// localHost is the name this machine is shown by.
func (m Model) localHost() string {
	return m.nodeName(m.snap.NodeID, m.snap.Hostname)
}

// sessionProjectValue adds the machine when the same project runs on more than
// one machine, and for a row on another machine.
func (m Model) sessionProjectValue(project, nodeID, host string) string {
	if project == "" {
		return ""
	}
	if nodeID != "" && nodeID != m.snap.NodeID {
		if host == "" {
			host = nodeID
		}
		return project + "@" + host
	}
	for _, p := range m.projectRows() {
		if strings.EqualFold(p.Name, project) && p.NodeID != nodeID {
			if host == "" {
				host = m.localHost()
			}
			return project + "@" + host
		}
	}
	return project
}

// usableSessionHarness keeps the wanted harness when the machine has it and is
// not signed out of it. Otherwise it is the first harness the machine has and
// is signed in to, then the first it has. A machine that never reported a list
// keeps the wanted one, and the default is Claude.
func (m Model) usableSessionHarness(want, nodeID string) string {
	node := m.nodeByIDOrHost(firstNonEmpty(nodeID, m.snap.NodeID))
	if node == nil || node.Harnesses == nil {
		return firstNonEmpty(want, "claude")
	}
	have := map[string]protocol.HarnessInfo{}
	for _, hi := range node.Harnesses {
		have[hi.Name] = hi
	}
	if hi, ok := have[want]; ok && hi.SignedIn != "no" {
		return want
	}
	for _, signedIn := range []bool{true, false} {
		for _, h := range sessionHarnessOrder {
			if hi, ok := have[h]; ok && (!signedIn || hi.SignedIn != "no") {
				return h
			}
		}
	}
	return want
}

// sessionDefaultsFor picks the most-used harness and model on the project's
// machine. Ties go to the most recently seen session.
func (m Model) sessionDefaultsFor(project, nodeID string) (string, string) {
	harness := m.topSessionValue(
		func(a protocol.AgentView) bool { return sessionAgentOf(a, project, nodeID) },
		func(a protocol.AgentView) string {
			if protocol.IsOwner(a.Harness) {
				return ""
			}
			return a.Harness
		})
	if harness != "" {
		if usable := m.usableSessionHarness(harness, nodeID); usable != harness {
			return usable, ""
		}
		model := m.topSessionValue(
			func(a protocol.AgentView) bool {
				return a.Harness == harness && sessionAgentOf(a, project, nodeID)
			},
			func(a protocol.AgentView) string { return a.Model })
		return harness, model
	}
	return m.usableSessionHarness("", nodeID), ""
}

// topSessionValue is the value that the most agents that match have, counted
// over the agents with a non-empty value. Ties go to the most recently seen
// agent, then to the lower name.
func (m Model) topSessionValue(match func(protocol.AgentView) bool, value func(protocol.AgentView) string) string {
	type count struct {
		n      int
		newest int64
	}
	counts := map[string]count{}
	for _, a := range m.snap.Agents {
		v := value(a)
		if v == "" || !match(a) {
			continue
		}
		c := counts[v]
		c.n++
		if a.LastSeen > c.newest {
			c.newest = a.LastSeen
		}
		counts[v] = c
	}
	best := ""
	var top count
	for name, c := range counts {
		if c.n > top.n || (c.n == top.n && (c.newest > top.newest || (c.newest == top.newest && name < best))) {
			best, top = name, c
		}
	}
	return best
}

// startSessionForm opens the form filled from the selected row.
func (m Model) startSessionForm() (Model, tea.Cmd) {
	a, ok := m.selectedAgent()
	if !ok {
		m.fail("Nothing is selected: pick a session first.")
		return m, nil
	}
	project := firstNonEmpty(a.Repo.Project, a.Profile.Project)
	if project == "" {
		m.fail("That session has no project: pick a project row or a node on the Graph.")
		return m, nil
	}
	host := m.nodeName(a.NodeID, a.Hostname)
	f := newSessionForm()
	f.nodeID, f.hostname = a.NodeID, host
	f.path = firstNonEmpty(a.Repo.Root, a.Cwd)
	f.in[sProject].SetValue(m.sessionProjectValue(project, a.NodeID, host))
	f.initialProject = f.value(sProject)
	f.in[sHarness].SetValue(m.usableSessionHarness(a.Harness, a.NodeID))
	return m.openSessionForm(f), textinput.Blink
}

// startSessionFormFromNode opens the same form filled from the Graph card.
func (m Model) startSessionFormFromNode() (Model, tea.Cmd) {
	node, ok := m.mapNode(m.mp.selected)
	if !ok || node.Kind == "architect" {
		m.fail("Pick a project to start a session in.")
		return m, nil
	}
	var hit *protocol.ProjectView
	for _, p := range m.projectRows() {
		if !strings.EqualFold(p.Name, node.Name) {
			continue
		}
		copy := p
		if p.NodeID == m.snap.NodeID {
			hit = &copy
			break
		}
		if hit == nil {
			hit = &copy
		}
	}
	nodeID, host, path := "", "", ""
	if hit != nil {
		nodeID, host, path = hit.NodeID, hit.Hostname, hit.Path
	}
	if nodeID == "" {
		for _, a := range m.snap.Agents {
			if firstNonEmpty(a.Repo.Project, a.Profile.Project) == node.Name {
				nodeID, host = a.NodeID, m.nodeName(a.NodeID, a.Hostname)
				path = firstNonEmpty(a.Repo.Root, a.Cwd)
				break
			}
		}
	}
	f := newSessionForm()
	f.nodeID, f.hostname, f.path = nodeID, host, path
	f.in[sProject].SetValue(m.sessionProjectValue(node.Name, nodeID, host))
	f.initialProject = f.value(sProject)
	harness, model := m.sessionDefaultsFor(node.Name, nodeID)
	f.in[sHarness].SetValue(harness)
	f.in[sModel].SetValue(model)
	return m.openSessionForm(f), textinput.Blink
}

// openSessionForm shows a filled form with its folder default applied.
func (m Model) openSessionForm(f sessionForm) Model {
	m.sform = f
	m.resetSessionFolder()
	m.mode = modeSessionForm
	m.notice = notice{}
	return m
}

// sessionAgentOf says whether an agent works on the project. An empty machine
// matches every machine.
func sessionAgentOf(a protocol.AgentView, project, nodeID string) bool {
	return strings.EqualFold(firstNonEmpty(a.Repo.Project, a.Profile.Project), project) &&
		(nodeID == "" || a.NodeID == nodeID)
}

// sessionProjectFolder is the main working tree of the form's project on its
// machine, or "" when the project is not known yet.
func (m Model) sessionProjectFolder(project, nodeID string) string {
	for _, p := range m.projectRows() {
		if strings.EqualFold(p.Name, project) && (nodeID == "" || p.NodeID == nodeID) {
			return p.Path
		}
	}
	return ""
}

// sessionFolderBusy tells whether a live session is working in the project
// folder. The reason is the project name: "agent-net is busy in the project
// folder" (docs/design/start-sessions.md).
func (m Model) sessionFolderBusy(project, nodeID, folder string) bool {
	if folder == "" {
		return false
	}
	for _, a := range m.snap.Agents {
		if !a.Online || a.Status != "busy" || !sessionAgentOf(a, project, nodeID) {
			continue
		}
		if firstNonEmpty(a.Repo.Worktree, a.Cwd) == folder {
			return true
		}
	}
	return false
}

// resetSessionFolder applies the folder default of the form's project: the
// project folder, or a new worktree when a live session is busy there.
func (m *Model) resetSessionFolder() {
	f := &m.sform
	project, nodeID := m.sessionFormTarget(*f)
	folder := m.sessionProjectFolder(project, nodeID)
	f.busy = ""
	f.folder = protocol.FolderProject
	if st := m.sessionPathState(*f); st.isPath {
		f.path = st.candidate
	} else if m.sessionFolderBusy(project, nodeID, folder) {
		f.busy = project + " is busy in the project folder"
		f.folder = protocol.FolderWorktree
	}
}

// setSessionFolder switches between the project folder and a new worktree.
func (m *Model) setSessionFolder(folder string) {
	f := &m.sform
	if folder != protocol.FolderWorktree {
		folder = protocol.FolderProject
	}
	f.folder = folder
}

// splitProjectMachine splits "name@machine" and "path@machine". A path may
// contain an @ of its own, so an @ only starts a machine when what follows it
// has no folder separator.
func splitProjectMachine(value string) (project, machine string) {
	value = strings.TrimSpace(value)
	if i := strings.LastIndex(value, "@"); i > 0 {
		suffix := strings.TrimSpace(value[i+1:])
		if suffix != "" && !strings.ContainsAny(suffix, `/\`) && !strings.HasPrefix(suffix, "~") {
			return strings.TrimSpace(value[:i]), suffix
		}
	}
	return value, ""
}

// nodeByIDOrHost finds a machine by its gateway ID or its host name.
func (m Model) nodeByIDOrHost(s string) *protocol.NodeView {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	for i := range m.snap.Nodes {
		if m.snap.Nodes[i].NodeID == s || strings.EqualFold(m.snap.Nodes[i].Hostname, s) {
			return &m.snap.Nodes[i]
		}
	}
	return nil
}

// sessionFormNode is the machine the form's project is on, or nil when it is
// not known yet. The typed value wins; the selected row fills in the rest.
func (m Model) sessionFormNode(f sessionForm) *protocol.NodeView {
	if _, _, node := m.resolveProject(f.value(sProject)); node != nil {
		return node
	}
	_, machine := splitProjectMachine(f.value(sProject))
	if node := m.nodeByIDOrHost(machine); node != nil {
		return node
	}
	return m.nodeByIDOrHost(f.nodeID)
}

// sessionRemoteHost is the other machine the form starts on, or "" for this
// machine.
func (m Model) sessionRemoteHost(f sessionForm) string {
	node := m.sessionFormNode(f)
	if node == nil || node.NodeID == m.snap.NodeID {
		return ""
	}
	return firstNonEmpty(node.Hostname, node.NodeID)
}

// sessionFormRefusal says why this version cannot start the form's session.
func (m Model) sessionFormRefusal(f sessionForm) string {
	const only = "only Claude, OpenCode, Codex, Pi and Antigravity for now"
	if why := m.sessionPathState(f).why; why != "" {
		return why
	}
	if h := strings.ToLower(f.value(sHarness)); h != "" && !slices.Contains(sessionHarnessOrder, h) {
		return only
	}
	if _, machine := splitProjectMachine(f.value(sProject)); machine != "" && m.nodeByIDOrHost(machine) == nil {
		return "no machine named " + machine
	}
	return ""
}

// sessionFormTarget is the project and machine ID the form works on: the
// project of the Project field, on the machine sessionFormNode finds.
func (m Model) sessionFormTarget(f sessionForm) (project, nodeID string) {
	project, _ = splitProjectMachine(f.value(sProject))
	nodeID = f.nodeID
	if node := m.sessionFormNode(f); node != nil {
		nodeID = node.NodeID
	}
	return project, nodeID
}

// completeSessionProject puts the common start of the matching project names
// in the Project field, like Tab does in the worker form. A path has no
// project candidates, so Tab just moves on from a path.
func (m *Model) completeSessionProject() bool {
	f := &m.sform
	cands := m.projectMatchNames(f.value(sProject))
	if len(cands) == 0 {
		return false
	}
	prefix := cands[0]
	for _, c := range cands[1:] {
		for !strings.HasPrefix(strings.ToLower(c), strings.ToLower(prefix)) {
			prefix = prefix[:len(prefix)-1]
		}
	}
	if len(cands) == 1 {
		prefix = cands[0]
	}
	if prefix == f.in[sProject].Value() {
		return false
	}
	f.in[sProject].SetValue(prefix)
	f.in[sProject].CursorEnd()
	return true
}

// sessionFormKey handles the keys of the form. It follows the same rules as the
// worker form: tab and enter move down, up moves back. Left and right act on
// the field that has the focus: the Harness, Model and Folder switches change
// their choice, and a text field moves its cursor.
func (m Model) sessionFormKey(k tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	k = normalizeKey(k)
	f := &m.sform
	key := keyAction(contextForm, k.String())
	switch key {
	case "cancel":
		m.mode = modeNormal
		m.say("Start cancelled.")
		return m, nil
	case "tab field", "next field", "submit":
		// Tab completes a project name before it moves on. Enter on the last
		// field sends the form.
		if key == "tab field" && f.cur == sProject && m.completeSessionProject() {
			return m, nil
		}
		if f.cur < sFirstMessage {
			return m, f.focus(f.stepField(f.cur, 1))
		}
		if key == "submit" {
			return m.submitSessionForm()
		}
		return m, nil
	case "previous field":
		if f.cur > sProject {
			return m, f.focus(f.stepField(f.cur, -1))
		}
		return m, nil
	case "previous choice", "next choice":
		delta := -1
		if key == "next choice" {
			delta = 1
		}
		switch f.cur {
		case sHarness:
			m.cycleSessionHarness(delta)
			return m, nil
		case sModel:
			m.cycleSessionModel(delta)
			return m, nil
		case sFolder:
			if f.worktree() {
				m.setSessionFolder(protocol.FolderProject)
			} else {
				m.setSessionFolder(protocol.FolderWorktree)
			}
			return m, nil
		}
		// A text field takes left and right as cursor movement below.
	}
	return m.sessionFormInput(k)
}

// sessionFormInput handles both native key presses and bracketed paste.
func (m Model) sessionFormInput(msg tea.Msg) (tea.Model, tea.Cmd) {
	f := &m.sform
	// The switches take no text, so a paste into one does nothing.
	if f.cur == sHarness || f.cur == sModel || f.cur == sFolder {
		return m, nil
	}
	f.err = ""
	var cmd tea.Cmd
	f.in[f.cur], cmd = f.in[f.cur].Update(msg)
	if f.cur == sProject && f.busy != "" && m.sessionPathState(*f).isPath {
		// The busy default belongs to the project the form opened on. A typed
		// path is another folder, so the default goes.
		f.busy = ""
		f.folder = protocol.FolderProject
	}
	return m, cmd
}

func (m Model) submitSessionForm() (tea.Model, tea.Cmd) {
	f := &m.sform
	if f.value(sProject) == "" {
		f.err = "Name the project."
		return m, f.focus(sProject)
	}
	if why := m.sessionFormRefusal(*f); why != "" {
		f.err = strings.ToUpper(why[:1]) + why[1:] + "."
		if m.sessionPathState(*f).why != "" || (f.nodeID != "" && f.nodeID != m.snap.NodeID) {
			return m, f.focus(sProject)
		}
		return m, f.focus(sHarness)
	}
	harness := strings.ToLower(f.value(sHarness))
	if harness == "" {
		harness = "claude"
	}
	branch := ""
	if f.folder == protocol.FolderWorktree {
		// An empty branch lets the daemon pick the lowest free agent-net name.
		branch = f.value(sBranch)
	}
	st := m.sessionPathState(*f)
	req := protocol.SessionStartRequest{Harness: harness, HerdrSocket: m.herdrSocket, HerdrPaneID: m.herdrPaneID,
		Model: f.value(sModel), FirstMessage: f.value(sFirstMessage), Folder: f.folder, Branch: branch}
	project := m.sessionFormProject(*f)
	host := m.localHost()
	what := project
	if st.isPath {
		req.Path = st.candidate
		what = m.tildePath(st.candidate)
	} else {
		req.Project = project
	}
	if node := m.sessionFormNode(*f); node != nil {
		if node.NodeID != m.snap.NodeID {
			req.NodeID = node.NodeID
		}
		host = firstNonEmpty(node.Hostname, host)
	}
	m.mode = modeNormal
	m.say("Starting " + sanitize(what) + " on " + sanitize(host) + "...")
	return m, m.sessionStartCmd(req)
}

// sessionFormProject resolves the project field to the name the daemon knows.
func (m Model) sessionFormProject(f sessionForm) string {
	project, _ := splitProjectMachine(f.value(sProject))
	return project
}

// sessionStartedMsg is the end of a session_start, after the session
// registered or the start failed.
type sessionStartedMsg struct {
	req protocol.SessionStartRequest
	res protocol.StartedSession
	err error
}

func (m Model) sessionStartCmd(req protocol.SessionStartRequest) tea.Cmd {
	src := m.src
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), operator.StartTimeout)
		defer cancel()
		res, err := src.SessionStart(ctx, req)
		if err != nil {
			return sessionStartedMsg{req: req, err: err}
		}
		ticker := time.NewTicker(150 * time.Millisecond)
		defer ticker.Stop()
		for res.Status == "starting" {
			select {
			case <-ctx.Done():
				return sessionStartedMsg{req: req, err: ctx.Err()}
			case <-ticker.C:
			}
			res, err = src.SessionStartGet(ctx, res.ID)
			if err != nil {
				return sessionStartedMsg{req: req, err: err}
			}
		}
		return sessionStartedMsg{req: req, res: res}
	}
}

func (m Model) onSessionStarted(r sessionStartedMsg) (Model, tea.Cmd) {
	refresh := func() tea.Cmd {
		if m.fetching {
			return nil
		}
		m.fetching = true
		return m.fetchCmd()
	}
	if r.err != nil {
		m.failErr(r.err, "Session not started: "+explain(r.err))
		return m, refresh()
	}
	host := m.nodeName(r.res.NodeID, firstNonEmpty(r.res.Hostname, m.localHost()))
	if r.res.Status == "needs_create" || r.res.Status == "needs_trust" {
		display := firstNonEmpty(r.res.Path, r.req.Path)
		if r.res.NodeID == "" || r.res.NodeID == m.snap.NodeID {
			display = m.tildePath(display)
		}
		kind := askCreateFolder
		if r.res.Status == "needs_trust" {
			kind = askTrustClaude
		}
		m.mode = modeNormal
		m.sessionPending = &sessionAsk{kind: kind, req: r.req, display: display, host: host}
		m.notice = notice{}
		return m, nil
	}
	if r.res.Status == "failed" && r.res.SuggestedChange != nil && r.res.SuggestedChange.Key == "max_agents" {
		message, _, _ := strings.Cut(r.res.Error, " Stop one,")
		m.mode = modeNormal
		m.sessionPending = &sessionAsk{kind: askRaiseMax, req: r.req, display: message, change: r.res.SuggestedChange}
		m.notice = notice{}
		return m, nil
	}
	if r.res.Status == "failed" {
		m.fail(firstNonEmpty(sanitize(r.res.Error), "The session did not start."))
		return m, refresh()
	}
	if r.res.Status != "started" {
		m.fail("The start did not finish.")
		return m, refresh()
	}
	host = m.nodeName(r.res.NodeID, firstNonEmpty(m.sform.hostname, m.localHost()))
	project := sanitize(firstNonEmpty(r.res.Project, m.sessionFormProject(m.sform)))
	harness := firstNonEmpty(r.res.Harness, r.req.Harness)
	if harness == "" {
		harness = "claude"
	}
	if r.res.EnterPlan != nil && r.res.EnterPlan.OpenedHerdr {
		m.say(sanitize(r.res.EnterPlan.Note))
		return m, refresh()
	}
	if r.res.EnterPlan != nil && len(r.res.EnterPlan.Argv) == 0 {
		m.fail(sanitize(firstNonEmpty(r.res.EnterPlan.Note, "The session started but could not be opened.")))
		return m, refresh()
	}
	if harness == "codex" {
		if r.res.EnterPlan == nil {
			m.fail("The daemon did not provide a Codex enter plan.")
			return m, refresh()
		}
		name := project + " (" + sanitize(host) + ")"
		plan := *r.res.EnterPlan
		return m, func() tea.Msg { return enterMsg{name: name, plan: plan} }
	}
	if r.req.FirstMessage != "" {
		enter := firstNonEmpty(sanitize(r.res.EnterNote), "Enter opens it.")
		m.say(fmt.Sprintf("started %s (%s) on %s: first message sent. %s", project, harness, sanitize(host), enter))
		return m, refresh()
	}
	if r.res.SessionID == "" {
		m.fail("The session started but the daemon did not register it yet: refresh and press enter on its row.")
		return m, refresh()
	}
	name := project + " (" + sanitize(host) + ")"
	m.say("Starting " + name + "...")
	return m, m.enterCmd(r.res.SessionID, name)
}

// sessionFieldNote is the right-hand note of a field.
func (m Model) sessionFieldNote(i sessionFormField) string {
	f := m.sform
	switch i {
	case sProject:
		if f.value(sProject) == "" {
			return ""
		}
		host, nodeID := f.hostname, f.nodeID
		node := m.sessionFormNode(f)
		if node != nil {
			host, nodeID = node.Hostname, node.NodeID
		}
		if host == "" {
			host = m.localHost()
		}
		note := "on " + host
		if f.path != "" && f.value(sProject) == f.initialProject && f.nodeID == nodeID {
			note += ", " + sanitize(f.path)
		}
		return note
	case sHarness:
		if f.value(sHarness) == "" {
			return "automatic choice: claude"
		}
		if node := m.sessionFormNode(f); node != nil && node.NodeID != m.snap.NodeID && len(node.Harnesses) > 0 {
			names := make([]string, 0, len(node.Harnesses))
			for _, hi := range node.Harnesses {
				names = append(names, hi.Name)
			}
			return node.Hostname + " has: " + strings.Join(names, ", ")
		}
	case sFolder:
		if f.busy != "" {
			return f.busy
		}
		return "no other session here"
	case sBranch:
		if f.worktree() && f.value(sBranch) == "" {
			return "empty: the start picks a free name"
		}
	}
	return ""
}

// fieldText is the value a field holds: the switch label, or the typed text.
func (f sessionForm) fieldText(i sessionFormField) string {
	switch i {
	case sFolder:
		return "◂ " + f.folderLabel() + " ▸"
	case sHarness:
		return "◂ " + sessionSwitchLabel(f.value(sHarness), "none") + " ▸"
	case sModel:
		return "◂ " + sessionSwitchLabel(f.value(sModel), "default") + " ▸"
	}
	return f.in[i].Value()
}

// fieldDisplay is fieldText as the form draws it: the switches in bold, and the
// text box while it has the focus.
func (f sessionForm) fieldDisplay(i sessionFormField) string {
	switch {
	case i == sFolder || i == sHarness || i == sModel:
		return sBold.Render(sanitize(f.fieldText(i)))
	case i == f.cur:
		return f.in[i].View()
	}
	return sanitize(f.in[i].Value())
}

// sessionFormView draws the form in the place of the session list. rows is the
// room it has, including its heading.
func (m Model) sessionFormView(w, rows int) []string {
	f := m.sform
	out := []string{section("New session", w)}
	const lw = 15
	// The notes line up in one column, after the longest visible value. This
	// keeps the branch note readable at 80 columns, and at the wider column of
	// the design mockup when there is room.
	noteCol := sessionValueCol + 19
	if w >= 100 {
		noteCol = 49
	}
	for i := sessionFormField(0); i < sFields; i++ {
		if i == sBranch && !f.worktree() {
			continue
		}
		if end := sessionValueCol + ansi.StringWidth(f.fieldText(i)) + 3; end > noteCol {
			noteCol = end
		}
	}
	indent := strings.Repeat(" ", sessionValueCol)
	for i := sessionFormField(0); i < sFields; i++ {
		if i == sBranch && !f.worktree() {
			continue
		}
		marker := "  "
		if i == f.cur {
			marker = "> "
		}
		line := marker + sBold.Render(cell(sessionFieldLabels[i], lw)) + f.fieldDisplay(i)
		if note := m.sessionFieldNote(i); note != "" {
			pad := noteCol - ansi.StringWidth(line)
			if pad < 3 {
				pad = 3
			}
			if room := w - ansi.StringWidth(line) - pad; room > 6 {
				line += strings.Repeat(" ", pad) + sDim.Render(clip(note, room))
			}
		}
		out = append(out, clip(line, w))
		if i == sProject && i == f.cur {
			out = append(out, sDim.Render(clip(indent+"type a project name or a path; tab completes", w)))
		}
		if i == sBranch && i == f.cur {
			out = append(out, sDim.Render(clip(indent+"type a branch name", w)))
		}
	}
	why := m.sessionFormRefusal(f)
	remote := m.sessionRemoteHost(f)
	enterHow := "empty: start and open it in herdr"
	if remote != "" {
		enterHow += " (on " + remote + ")"
	}
	if strings.EqualFold(f.value(sHarness), "codex") {
		out = append(out, sDim.Render(clip(indent+enterHow, w)))
		if remote != "" {
			out = append(out, sDim.Render(clip(indent+"codex: opens it now on "+remote, w)))
		} else {
			out = append(out, sDim.Render(clip(indent+"codex: opens it now", w)))
		}
	} else if strings.TrimSpace(f.in[sFirstMessage].Value()) == "" {
		out = append(out, sDim.Render(clip(indent+enterHow, w)))
		out = append(out, sDim.Render(clip(indent+"text: send this and open it in herdr", w)))
	} else {
		out = append(out, sDim.Render(clip(indent+"enter: send this and open it in herdr", w)))
	}
	switch {
	case why != "":
		out = append(out, sBad.Render(clip("  ! "+why+".", w)))
	case f.err != "":
		out = append(out, sBad.Render(clip("  ! "+f.err, w)))
	}
	for len(out) < rows {
		out = append(out, "")
	}
	if len(out) > rows {
		out = out[:rows]
	}
	return out
}

// The paths typed in the Project field (docs/design/start-sessions.md, build
// plan part 10). A path starts where it points: an existing folder that
// agent-net does not know is registered, a missing one is created with git init
// only after the owner says yes, and a path outside the home folder of the
// machine is refused. The daemon applies these checks on the machine that runs
// the start.

type sessionAskKind int

const (
	askCreateFolder sessionAskKind = iota
	askTrustClaude
	askRaiseMax
)

// sessionAsk is the one extra question of a start: create a missing folder, or
// trust an existing one for Claude Code.
type sessionAsk struct {
	kind    sessionAskKind
	req     protocol.SessionStartRequest
	display string // the folder as the owner typed or sees it
	host    string
	change  *protocol.SettingsChange
}

// parts splits the question into the text before the name, the name, and the
// text after it, so the notice line can set the name apart.
func (a sessionAsk) parts() (prefix, name, suffix string) {
	switch a.kind {
	case askCreateFolder:
		return "Create ", sanitize(a.display), " on " + sanitize(a.host) + " and run git init?"
	case askTrustClaude:
		return "Trust ", sanitize(a.display), " for Claude Code?"
	}
	return "", sanitize(a.display), ""
}

// question is the whole question as one line of text.
func (a sessionAsk) question() string {
	prefix, name, suffix := a.parts()
	return prefix + name + suffix
}

// localHomeDir is the home folder of the local user, with links resolved.
func localHomeDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	if real, err := filepath.EvalSymlinks(home); err == nil {
		home = real
	}
	return filepath.Clean(home)
}

// tildePath shows a local path with ~ in place of the home folder.
func (m Model) tildePath(path string) string {
	if m.home == "" || path == "" {
		return path
	}
	if path == m.home {
		return "~"
	}
	if strings.HasPrefix(path, m.home+string(filepath.Separator)) {
		return "~/" + filepath.ToSlash(strings.TrimPrefix(path, m.home+string(filepath.Separator)))
	}
	return path
}

// sessionPathState is what the Project field names: a folder to start in, or a
// project. It reads only the form and the snapshot, never the disk. A path is
// sent as typed, with ~ kept, and the daemon resolves it on its machine.
type sessionPathState struct {
	isPath    bool
	candidate string // the folder that is sent to the daemon
	why       string // why the field cannot start a session
}

// sessionPathState resolves the Project field: a known project, or a path.
func (m Model) sessionPathState(f sessionForm) sessionPathState {
	var st sessionPathState
	value := f.value(sProject)
	if value == "" {
		return st
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			st.why = "the path has a control character"
			return st
		}
	}
	project, machine := splitProjectMachine(value)
	node := m.nodeByIDOrHost(machine)
	if node == nil {
		node = m.nodeByIDOrHost(f.nodeID)
	}

	knownName := strings.EqualFold(value, f.initialProject)
	for _, p := range m.projectRows() {
		if !strings.EqualFold(p.Name, project) {
			continue
		}
		if machine != "" && !strings.EqualFold(p.Hostname, machine) && p.NodeID != machine {
			continue
		}
		knownName = true
		break
	}
	if !knownName {
		// A project can be known from a session before it is in the registry.
		for _, a := range m.snap.Agents {
			if protocol.IsOwner(a.Harness) || !strings.EqualFold(firstNonEmpty(a.Repo.Project, a.Profile.Project), project) {
				continue
			}
			if node != nil && a.NodeID != node.NodeID {
				continue
			}
			knownName = true
			break
		}
	}
	explicit := strings.HasPrefix(value, "/") || strings.HasPrefix(value, "~") ||
		strings.HasPrefix(project, "/") || strings.HasPrefix(project, "~")
	switch {
	case explicit:
		st.isPath, st.candidate = true, project
	case strings.ContainsAny(project, `/\`):
		st.isPath = true
		st.why = "the path must be absolute or start with ~"
	case !knownName && project != "" && !strings.ContainsAny(project, " \t"):
		// Open question 5: a bare name that is no project goes under the
		// folder that holds most registered projects on that machine.
		st.isPath = true
		if parent := m.sessionProjectParent(node); parent != "" {
			st.candidate = filepath.Join(parent, project)
		} else {
			st.candidate = "~/code/" + project
		}
	}
	return st
}

// sessionProjectParent is the folder that holds most registered projects on
// the machine (open question 5), or "" when no project is known there.
func (m Model) sessionProjectParent(node *protocol.NodeView) string {
	counts := map[string]int{}
	for _, p := range m.projectRows() {
		if p.Path == "" {
			continue
		}
		if node != nil && p.NodeID != node.NodeID {
			continue
		}
		counts[filepath.Dir(filepath.Clean(p.Path))]++
	}
	var best string
	bestN := 0
	dirs := make([]string, 0, len(counts))
	for dir := range counts {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)
	for _, dir := range dirs {
		if counts[dir] > bestN {
			best, bestN = dir, counts[dir]
		}
	}
	return best
}

// sessionPendingKey answers the one question a start is waiting on.
func (m Model) sessionPendingKey(k tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if m.sessionPending.kind == askRaiseMax {
		switch k.String() {
		case "esc":
			m.sessionPending = nil
			m.say("Start cancelled.")
			return m, nil
		case "y":
			ask := *m.sessionPending
			m.sessionPending = nil
			m.mode = modeNormal
			src, ok := m.src.(localCaller)
			if !ok {
				m.fail("Settings unavailable.")
				return m, nil
			}
			start := m.sessionStartCmd(ask.req)
			return m, func() tea.Msg {
				ctx, cancel := context.WithTimeout(context.Background(), Timeout)
				defer cancel()
				_, err := src.Call(ctx, "settings_write", protocol.SettingsWrite{Changes: []protocol.SettingsChange{*ask.change}, Reason: "Raise max agents and start"})
				if err != nil {
					return sessionStartedMsg{req: ask.req, err: err}
				}
				return start()
			}
		default:
			return m, nil
		}
	}
	yes, no := confirmAnswer(k)
	if !yes && !no {
		return m, nil
	}
	ask := *m.sessionPending
	m.sessionPending = nil
	if no {
		if ask.kind == askTrustClaude {
			m.say("Not started: Claude Code does not trust this folder.")
		} else {
			m.say("Not created.")
		}
		return m, nil
	}
	req := ask.req
	switch ask.kind {
	case askCreateFolder:
		req.Create = true
		m.say("Creating " + sanitize(ask.display) + " on " + sanitize(ask.host) + "...")
	case askTrustClaude:
		req.TrustClaude = true
		m.say("Starting " + sanitize(ask.display) + "...")
	}
	m.mode = modeNormal
	return m, m.sessionStartCmd(req)
}
