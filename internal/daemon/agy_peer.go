package daemon

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/niparis/agent-net/internal/protocol"
)

// agyAdapter discovers only processes which reported SessionStart through a
// hook. The hook's kernel-reported process ancestry identifies the particular
// agy process even when several sessions have the same working directory.
type agyAdapter struct {
	d         *Daemon
	summaries string
	kick      chan struct{}
	refreshMu sync.Mutex
	mu        sync.Mutex
	peers     map[string]protocol.SessionInfo
	pending   map[string][]protocol.Message
	saved     map[string]agyMainRow // rows in the state database; guarded by refreshMu
}

func newAgyAdapter(d *Daemon) *agyAdapter {
	a := &agyAdapter{d: d, summaries: d.cfg.AgySummaries, kick: make(chan struct{}, 1), peers: map[string]protocol.SessionInfo{}, pending: map[string][]protocol.Message{}, saved: map[string]agyMainRow{}}
	// loadAgyMains ran first: every event now is a row of the state database.
	d.mu.Lock()
	for id, e := range d.agyEvents {
		a.saved[id] = agyMainOf(id, e)
	}
	restored := len(d.agyEvents) > 0
	d.mu.Unlock()
	if restored {
		a.wake()
	}
	return a
}
func (a *agyAdapter) Harness() string { return "agy" }
func (a *agyAdapter) Start(ctx context.Context, _ Host) error {
	a.d.wg.Add(1)
	go func() {
		defer a.d.wg.Done()
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				a.refresh()
			case <-a.kick:
				a.refresh()
			}
		}
	}()
	return nil
}
func (a *agyAdapter) wake() {
	select {
	case a.kick <- struct{}{}:
	default:
	}
}
func agyProcess(pid int) bool {
	args := processArgs(pid)
	if len(args) == 0 {
		return false
	}
	if filepath.Base(args[0]) == "agy" {
		return true
	}
	// agy may be launched by node with its script as argv[1].
	return len(args) > 1 && (filepath.Base(args[0]) == "node" || filepath.Base(args[0]) == "nodejs") && filepath.Base(args[1]) == "agy"
}
func agyAncestor(pid int) int {
	for p, depth := pid, 0; p > 1 && depth < 64; depth++ {
		if agyProcess(p) {
			return p
		}
		parent, err := processParentPID(p)
		if err != nil {
			break
		}
		p = parent
	}
	return 0
}
func agyWorkspace(pid int, paths []string) string {
	cwd := agyProcessCwd(pid)
	if cwd == "" {
		return ""
	}
	cwd = filepath.Clean(cwd)
	for _, p := range paths {
		if !filepath.IsAbs(p) {
			continue
		}
		clean := filepath.Clean(p)
		if resolved, err := filepath.EvalSymlinks(clean); err == nil {
			clean = resolved
		}
		if clean == cwd {
			return cwd
		}
	}
	return ""
}
func (a *agyAdapter) has(id string, pid int) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	p, ok := a.peers[id]
	return ok && p.PID == pid
}

// summariesData tolerates databases from different agy versions with missing
// optional columns. It never creates a database or changes agy's files.
func (a *agyAdapter) summariesData() map[string]agySummary {
	result := map[string]agySummary{}
	if a.summaries == "" {
		return result
	}
	if _, err := os.Stat(a.summaries); err != nil {
		return result
	}
	u := url.URL{Scheme: "file", Path: a.summaries}
	db, err := sql.Open("sqlite", u.String()+"?mode=ro&_pragma=busy_timeout(100)")
	if err != nil {
		return result
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	columns := map[string]bool{}
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(conversation_summaries)`)
	if err != nil {
		return result
	}
	for rows.Next() {
		var n, notnull, pk int
		var name, typ string
		var def any
		if rows.Scan(&n, &name, &typ, &notnull, &def, &pk) == nil {
			columns[name] = true
		}
	}
	rows.Close()
	if !columns["conversation_id"] {
		return result
	}
	title, parent := "''", "''"
	if columns["title"] {
		title = "COALESCE(title,'')"
	}
	if columns["parent_conversation_id"] {
		parent = "COALESCE(parent_conversation_id,'')"
	}
	rows, err = db.QueryContext(ctx, `SELECT conversation_id, `+title+`, `+parent+` FROM conversation_summaries`)
	if err != nil {
		return result
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var s agySummary
		if rows.Scan(&id, &s.title, &s.parent) == nil {
			result[id] = s
		}
	}
	return result
}

type agySummary struct{ title, parent string }

func (a *agyAdapter) refresh() {
	// Typing calls herdr, so it runs after the refresh lock is released.
	for _, peer := range a.refreshSessions() {
		a.typeQueued(peer)
	}
}

// refreshSessions registers the live sessions and returns the idle ones that
// have messages waiting.
func (a *agyAdapter) refreshSessions() []protocol.SessionInfo {
	a.refreshMu.Lock()
	defer a.refreshMu.Unlock()
	d := a.d
	d.mu.Lock()
	events := make(map[string]antigravityEvent, len(d.agyEvents))
	for k, v := range d.agyEvents {
		events[k] = v
	}
	d.mu.Unlock()
	summaries := a.summariesData()
	var infos []protocol.SessionInfo
	for id, e := range events {
		cwd := agyWorkspace(e.PID, e.WorkspacePaths)
		if !e.Started || e.PID <= 1 || !agyProcess(e.PID) || e.ProcessStart == "" || agyProcessStart(e.PID) != e.ProcessStart || cwd == "" || d.agyWorkerConversation(id) || d.workerForPeer(e.PID) != nil || summaries[id].parent != "" {
			continue
		}
		// A pane agent-net opened for a start carries that start's ID. Claim
		// the conversation agy created before the session is registered, so
		// the start knows the native ID it waits for.
		d.claimAgyStart(e.StartRef, id, cwd)
		status := "unknown"
		if e.idle() {
			status = "idle"
		} else if e.Event == "PreInvocation" || e.Event == "PreToolUse" || e.Event == "Stop" {
			// A Stop without fully_idle is a turn still running, as when the
			// hook returns a continuation.
			status = "busy"
		}
		name := strings.TrimSpace(summaries[id].title)
		if name == "" {
			name = filepath.Base(cwd)
		}
		infos = append(infos, protocol.SessionInfo{Harness: "agy", NativeID: id, PID: e.PID, Cwd: cwd, Name: name, Status: status, Delivery: "agy-hook", LastActive: e.Time.Unix()})
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].NativeID < infos[j].NativeID })
	peers := map[string]protocol.SessionInfo{}
	registered := map[string]bool{}
	for _, info := range infos {
		peers[info.NativeID] = info
		registered[info.NativeID] = true
	}
	a.saveAgyMains(events, registered)
	var waiting []protocol.SessionInfo
	a.mu.Lock()
	a.peers = peers
	for _, info := range infos {
		if info.Status == "idle" && len(a.pending[info.NativeID]) > 0 {
			waiting = append(waiting, info)
		}
	}
	a.mu.Unlock()
	d.SetSessions("agy", infos)
	return waiting
}

func (a *agyAdapter) Deliver(ctx context.Context, target protocol.SessionInfo, m protocol.Message) Result {
	a.mu.Lock()
	peer, ok := a.peers[target.NativeID]
	if !ok || peer.PID != target.PID {
		a.mu.Unlock()
		return Result{Detail: "this Antigravity session is no longer open"}
	}
	for _, q := range a.pending[target.NativeID] {
		if q.ID == m.ID {
			a.mu.Unlock()
			return Result{Queued: true, Detail: "waiting for the session's next turn"}
		}
	}
	// Queue busy and unknown sessions atomically with their hooks.
	a.d.mu.Lock()
	event := a.d.agyEvents[target.NativeID]
	a.d.mu.Unlock()
	if !event.idle() {
		a.pending[target.NativeID] = append(a.pending[target.NativeID], m)
		a.mu.Unlock()
		return Result{Queued: true, Detail: "waiting for the session's next turn"}
	}
	a.mu.Unlock()
	if event.idle() {
		if sent, uncertain := a.typeInHerdr(peer, codexFrame(m)); sent || uncertain {
			if uncertain {
				return Result{Uncertain: true, Detail: "write failed after connecting; the message may have arrived"}
			}
			return Result{Delivered: true, Detail: "typed into herdr"}
		}
	}
	a.mu.Lock()
	for _, q := range a.pending[target.NativeID] {
		if q.ID == m.ID {
			a.mu.Unlock()
			return Result{Queued: true, Detail: "waiting for the session's next turn"}
		}
	}
	a.pending[target.NativeID] = append(a.pending[target.NativeID], m)
	a.mu.Unlock()
	return Result{Queued: true, Detail: "waiting for the session's next turn"}
}

// herdrTypeable says whether text may be typed into a pane. Terminal control
// characters could be interpreted as keys by the pane. A hook can deliver
// them as data without typing them into a terminal.
func herdrTypeable(text string) bool {
	for _, r := range text {
		if r != '\n' && unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// agyHerdrPane is a pane of agent-net's own herdr.
type agyHerdrPane struct{ bin, socket, pane string }

// agentNetPane finds the pane of agent-net's herdr that runs the session.
// Typing is a write. The owner's own herdr is read-only (decision 0154), so a
// session there is not found and gets its messages from its next hook.
func (a *agyAdapter) agentNetPane(info protocol.SessionInfo) (agyHerdrPane, bool) {
	h, found := findHerdrPane(info.PID)
	if !found {
		h, found = findHerdrServer(info.PID)
	}
	bin := a.d.herdrBinary(h.bin)
	if !found || bin == "" {
		return agyHerdrPane{}, false
	}
	panes, socket, err := a.d.herdrPanesFromServer(bin, h)
	if err != nil || !a.d.isAgentNetHerdr(bin, socket) {
		return agyHerdrPane{}, false
	}
	chain := pidChain(info.PID)
	for _, pane := range panes {
		if !herdrIDRe.MatchString(pane.PaneID) {
			continue
		}
		reported := pane.Session != nil && pane.Session.Agent == "agy" && pane.Session.Kind == "id" && pane.Session.Value == info.NativeID
		if reported || a.d.herdrHolds(bin, socket, pane.PaneID, chain) {
			return agyHerdrPane{bin: bin, socket: socket, pane: pane.PaneID}, true
		}
	}
	return agyHerdrPane{}, false
}

func (a *agyAdapter) typeInHerdr(info protocol.SessionInfo, text string) (sent, uncertain bool) {
	if !herdrTypeable(text) {
		return false, false
	}
	pane, ok := a.agentNetPane(info)
	if !ok {
		return false, false
	}
	return a.typeInPane(info, pane, text)
}

// typeInPane takes the idle session's turn, then types text and Enter. The
// text starts a turn, so the session stops being idle at once: a second
// message waits for that turn's hook instead of being typed while agy reads
// the first.
func (a *agyAdapter) typeInPane(info protocol.SessionInfo, pane agyHerdrPane, text string) (sent, uncertain bool) {
	start := agyProcessStart(info.PID)
	a.d.mu.Lock()
	event := a.d.agyEvents[info.NativeID]
	idle := event.idle() && event.PID == info.PID && start != "" && start == event.ProcessStart
	if idle {
		event.FullyIdle = false
		a.d.agyEvents[info.NativeID] = event
	}
	a.d.mu.Unlock()
	if !idle {
		return false, false
	}
	// The session is no longer idle; show and save that.
	defer a.wake()
	if _, err := a.d.herdrRun(pane.bin, pane.socket, "pane", "send-text", pane.pane, text); err != nil {
		return false, true
	}
	if _, err := a.d.herdrRun(pane.bin, pane.socket, "pane", "send-keys", pane.pane, "enter"); err != nil {
		return false, true
	}
	return true, false
}

// typeQueued types the first waiting message of an idle session into its pane
// of agent-net's herdr. A message waits there when it came while the session
// was busy or unknown and no hook took it, as for a resumed agy, which sends
// no hook until its first prompt. The other messages go with the hooks of the
// turn it starts.
func (a *agyAdapter) typeQueued(peer protocol.SessionInfo) {
	var m protocol.Message
	found := false
	a.mu.Lock()
	for _, q := range a.pending[peer.NativeID] {
		if q.ExpiresAt.IsZero() || time.Now().Before(q.ExpiresAt) {
			m, found = q, true
			break
		}
	}
	a.mu.Unlock()
	if !found {
		return
	}
	text := codexFrame(m)
	if !herdrTypeable(text) {
		return
	}
	pane, ok := a.agentNetPane(peer)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// A delivery in progress owns the message, and it stays queued.
	if a.delivering(m.ID) {
		return
	}
	if !a.d.startDelivery(ctx, m) {
		// startDelivery reported an earlier result of the message. Another
		// delivery that began in between still owns it.
		if !a.delivering(m.ID) {
			a.unqueue(peer.NativeID, m.ID)
		}
		return
	}
	defer a.d.releaseDelivery(m.ID)
	if !a.unqueue(peer.NativeID, m.ID) {
		// A hook dropped it as expired meanwhile.
		if err := a.d.st.clearDelivery(m.ID); err != nil {
			a.d.Logf("agy: cannot clear delivery %s: %v", m.ID, err)
		}
		return
	}
	sent, uncertain := a.typeInPane(peer, pane, text)
	switch {
	case uncertain:
		a.d.finishDelivery(ctx, m, Result{Uncertain: true, Detail: "write failed after connecting; the message may have arrived"})
	case sent:
		a.d.finishDelivery(ctx, m, Result{Delivered: true, Detail: "typed into herdr"})
	default:
		// The session began a turn since the refresh; that turn's hook takes it.
		a.mu.Lock()
		a.pending[peer.NativeID] = append([]protocol.Message{m}, a.pending[peer.NativeID]...)
		a.mu.Unlock()
		if err := a.d.st.clearDelivery(m.ID); err != nil {
			a.d.Logf("agy: cannot clear delivery %s: %v", m.ID, err)
		}
	}
}

func (a *agyAdapter) delivering(id string) bool {
	a.d.mu.Lock()
	defer a.d.mu.Unlock()
	return a.d.inflight[id] != nil
}

// unqueue removes the message from the session's queue and says whether it
// was there.
func (a *agyAdapter) unqueue(native, id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	queue := a.pending[native]
	for i, q := range queue {
		if q.ID == id {
			queue = append(queue[:i:i], queue[i+1:]...)
			if len(queue) == 0 {
				delete(a.pending, native)
			} else {
				a.pending[native] = queue
			}
			return true
		}
	}
	return false
}

// takeHook runs under a.mu so delivery cannot be lost between a hook and queueing.
func (a *agyAdapter) takeHook(e antigravityEvent, pid int) *agyHookReply {
	if e.Event != "Stop" && e.Event != "PreInvocation" {
		return &agyHookReply{value: map[string]any{}}
	}
	peer, ok := a.peers[e.ConversationID]
	if !ok || !pidChain(pid)[peer.PID] || a.d.agyWorkerConversation(e.ConversationID) {
		return &agyHookReply{value: map[string]any{}}
	}
	var frames []string
	var delivered, remaining []protocol.Message
	// Bound intent writes as well as reply size. Without a durable intent,
	// leave the message queued and do not include it in the hook response.
	writeCtx, cancelWrite := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancelWrite()
	// The local client has a 4 MiB response limit. Bound the JSON-escaped
	// output, leaving the rest for the next hook in their original order.
	size := 0
	for _, m := range a.pending[e.ConversationID] {
		if !m.ExpiresAt.IsZero() && time.Now().After(m.ExpiresAt) {
			continue
		}
		frame := codexFrame(m)
		encoded, _ := json.Marshal(frame)
		if (len(frames) >= 16 || size+len(encoded)+16 > 900*1024) && len(frames) > 0 {
			remaining = append(remaining, m)
			continue
		}
		if len(remaining) > 0 {
			remaining = append(remaining, m)
			continue
		}
		a.d.mu.Lock()
		done := a.d.inflight[m.ID]
		a.d.mu.Unlock()
		if done != nil {
			select {
			case <-done:
			case <-writeCtx.Done():
				remaining = append(remaining, m)
				continue
			}
		}
		if !a.d.startDelivery(writeCtx, m) {
			remaining = append(remaining, m)
			continue
		}
		size += len(encoded) + 16
		frames = append(frames, frame)
		delivered = append(delivered, m)
	}
	if len(remaining) == 0 {
		delete(a.pending, e.ConversationID)
	} else {
		a.pending[e.ConversationID] = remaining
	}

	if len(frames) == 0 {
		return &agyHookReply{value: map[string]any{}}
	}
	text := strings.Join(frames, "\n\n")
	if e.Event == "Stop" {
		// The continuation immediately starts another turn; do not type an
		// idle message into its pane during the gap before PreInvocation.
		a.d.mu.Lock()
		current := a.d.agyEvents[e.ConversationID]
		current.FullyIdle = false
		a.d.agyEvents[e.ConversationID] = current
		a.d.mu.Unlock()
		return &agyHookReply{value: map[string]any{"decision": "continue", "reason": text}, daemon: a.d, messages: delivered}
	}
	return &agyHookReply{value: map[string]any{"injectSteps": []map[string]string{{"userMessage": text}}}, daemon: a.d, messages: delivered}
}

func (lc *localConn) helloInteractiveAgy(p helloParams, pid int) (any, error) {
	d := lc.d
	lc.mu.Lock()
	lc.client, lc.peerPID, lc.agyNativeID = "mcp", pid, p.NativeID
	lc.mu.Unlock()
	if lc.bindInteractiveAgy() {
		lc.mu.Lock()
		ls := lc.ls
		lc.mu.Unlock()
		return d.mcpHelloResult(ls, "agy", p.Version), nil
	}
	return map[string]any{"node_id": d.cfg.NodeID, "version": d.helloVersion()}, nil
}
func (lc *localConn) bindInteractiveAgy() bool {
	lc.mu.Lock()
	id, pid, previous := lc.agyNativeID, lc.peerPID, lc.ls
	lc.mu.Unlock()
	if id == "" {
		return false
	}
	a, ok := lc.d.adapters["agy"].(*agyAdapter)
	var peer protocol.SessionInfo
	if ok {
		a.mu.Lock()
		peer, ok = a.peers[id]
		a.mu.Unlock()
	}
	if ok && agyProcess(peer.PID) && pidChain(pid)[peer.PID] && !lc.d.agyWorkerConversation(id) {
		start := agyProcessStart(peer.PID)
		lc.d.mu.Lock()
		ls := lc.d.sessions[key("agy", id)]
		event := lc.d.agyEvents[id]
		if ls != nil && (ls.info.PID != peer.PID || event.ProcessStart == "" || start != event.ProcessStart) {
			ls = nil
		}
		lc.d.mu.Unlock()
		if ls != nil {
			if ls != previous {
				lc.bind("mcp", ls)
				lc.d.noteMCPHello(id)
			}
			return true
		}
	}
	lc.mu.Lock()
	lc.ls = nil
	lc.mu.Unlock()
	return false
}
