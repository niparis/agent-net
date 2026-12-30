package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// Interactive Codex sessions as peers (decision 0012).
//
// Codex windows run their threads on a shared local app server (the "daemon",
// `daemon_auto_start`). This adapter is a read-only client of it: it lists the
// threads the server holds in memory, which are the ones open in a window (the
// server drops a thread with no window and no activity after a delay), and
// registers each as a session. A message is delivered with `thread/queue/add`,
// which the window shows as a message from the user. The adapter never starts or
// resumes a thread. Separate subscriptions restore live peers during startup
// and reconnect adoption (codex_retention.go), without answering approvals.
//
// The same type delivers to Codex workers, which live in a private app server
// (worker_codex.go) and are not in the shared server's list.
type codexAdapter struct {
	d *Daemon

	interval time.Duration // how often the loaded threads are listed
	retry    time.Duration // how often a missing server is tried again

	mu      sync.Mutex
	rpc     *codexRPC
	threads map[string]codexThread
	started bool
	kick    chan struct{}
	// queued holds the messages whose delivery check is open, by message ID.
	// The value is true once Codex reports the message taken into a turn
	// (codex_delivery.go).
	queued map[string]bool
	// dropped is a hash of the last dropped owner input per thread, so repeats
	// log once and no prompt text is kept or logged.
	dropped map[string][sha256.Size]byte
	// turns is the active turn of each thread, from turn/started to
	// turn/completed. turn/steer needs it (decision 0180).
	turns map[string]string
	// launches holds the threads of start and resume answers until a listing
	// returns them or confirms they are no longer live. launchSeq counts them.
	launches  map[string]codexLaunch
	launchSeq uint64
}

type codexLaunch struct {
	thread codexThread
	seq    uint64
}

// codexThread is what the adapter keeps of one open thread.
type codexThread struct {
	ID, Cwd, Name, Model, Status, Mode, Path string
	Activity                                 int64
	Wait                                     *protocol.Waiting // from the thread's active flags
}

func newCodexAdapter(d *Daemon) *codexAdapter {
	interval := d.cfg.CodexInterval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	return &codexAdapter{d: d, interval: interval, retry: min(interval, 3*time.Second),
		threads: map[string]codexThread{}, launches: map[string]codexLaunch{}, kick: make(chan struct{}, 1)}
}

func (a *codexAdapter) Harness() string { return "codex" }

// Start runs the discovery loop. It does nothing without a Codex home folder.
func (a *codexAdapter) Start(ctx context.Context, _ Host) error {
	if a.d.cfg.CodexHome == "" {
		return nil
	}
	a.mu.Lock()
	if a.started {
		a.mu.Unlock()
		return nil
	}
	a.started = true
	a.mu.Unlock()
	a.d.wg.Add(1)
	go func() { defer a.d.wg.Done(); a.loop(ctx) }()
	return nil
}

func (a *codexAdapter) loop(ctx context.Context) {
	sock := codexSocketPath(a.d.cfg.CodexHome)
	lastErr := ""
	for ctx.Err() == nil {
		rpc, err := dialCodexSocket(ctx, sock, a.d.helloVersion(), a.onNote)
		if err != nil {
			// One line per change, so a machine without a Codex daemon is quiet.
			if msg := err.Error(); msg != lastErr {
				a.d.Logf("codex: no shared app server at %s yet (%v); trying again", sock, err)
				lastErr = msg
			}
			sleepCtx(ctx, a.retry)
			continue
		}
		lastErr = ""
		a.d.Logf("codex: connected to the shared app server (pid %d)", rpc.pid)
		a.mu.Lock()
		a.rpc = rpc
		a.mu.Unlock()
		a.d.adoptOwnerCodex(ctx)
		a.watch(ctx, rpc)
		rpc.close()
		a.mu.Lock()
		a.rpc, a.threads, a.turns = nil, map[string]codexThread{}, nil
		clear(a.launches)
		a.mu.Unlock()
		a.d.SetSessions("codex", nil)
		if ctx.Err() == nil {
			a.d.Logf("codex: lost the shared app server; trying again")
		}
	}
}

// defaultCodexHome is ~/.codex, where Codex keeps its files when CODEX_HOME is
// not set.
func defaultCodexHome() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(h, ".codex")
}

func sleepCtx(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// onNote reacts to the notifications every client gets: a thread started, a
// thread changed status, a thread got a name.
func (a *codexAdapter) onNote(method string, raw json.RawMessage) {
	if method == "thread/started" {
		a.d.codexThreadStarts.Add(1)
	}
	a.d.noteCodexCTOCompaction(method, raw)
	a.noteCompaction(method, raw)
	if strings.HasPrefix(method, "item/") || strings.HasPrefix(method, "turn/") {
		var p struct {
			ThreadID string `json:"threadId"`
		}
		if json.Unmarshal(raw, &p) == nil && p.ThreadID != "" {
			a.d.mu.Lock()
			ls := a.d.sessions[key("codex", p.ThreadID)]
			a.d.mu.Unlock()
			if ls != nil {
				a.d.touchHarness(ls, time.Now())
			}
		}
	}
	if method == "item/started" {
		a.onUserMessage(raw)
		a.noteQueuedTaken(raw)
	}
	if method == "thread/status/changed" || method == "thread/readState/changed" {
		var p struct {
			ThreadID string `json:"threadId"`
			Status   struct {
				Type string `json:"type"`
			} `json:"status"`
		}
		if json.Unmarshal(raw, &p) == nil && p.ThreadID != "" && (method == "thread/readState/changed" || p.Status.Type == "idle") {
			a.d.mu.Lock()
			ls := a.d.sessions[key("codex", p.ThreadID)]
			a.d.mu.Unlock()
			if ls != nil {
				if sid := a.d.currentSessionID(ls); sid != "" {
					a.d.sweepOnTurnEvent(sid)
				}
			}
		}
	}
	if method == "turn/started" {
		var p struct {
			ThreadID string `json:"threadId"`
			Turn     struct {
				ID string `json:"id"`
			} `json:"turn"`
		}
		if json.Unmarshal(raw, &p) == nil && p.ThreadID != "" {
			a.setTurn(p.ThreadID, p.Turn.ID)
			a.d.mu.Lock()
			ls := a.d.sessions[key("codex", p.ThreadID)]
			a.d.mu.Unlock()
			if ls != nil {
				a.d.setWaiting(ls, nil)
				a.d.mu.Lock()
				ls.turnStartedLocked()
				a.d.mu.Unlock()
			}
		}
	}
	if method == "turn/completed" {
		var p struct {
			ThreadID string `json:"threadId"`
		}
		if json.Unmarshal(raw, &p) == nil {
			a.setTurn(p.ThreadID, "")
		}
		a.turnCompleted(raw)
	}
	if method == "thread/archived" {
		var p struct {
			ThreadID string `json:"threadId"`
		}
		if json.Unmarshal(raw, &p) == nil && p.ThreadID != "" {
			if sid := a.d.SessionID("codex", p.ThreadID); sid != "" {
				go a.d.call(context.Background(), "session.archive", protocol.SessionRemove{SessionID: sid})
			}
		}
	}

	switch method {
	case "thread/started", "thread/closed", "thread/status/changed", "thread/name/updated", "thread/archived", "thread/deleted":
		select {
		case a.kick <- struct{}{}:
		default:
		}
	}
}

// turnCompleted reads how a turn ended. A failed turn with a usage limit
// limits the thread; a completed one clears the limit (limits.go).
func (a *codexAdapter) turnCompleted(raw json.RawMessage) {
	var p struct {
		ThreadID string `json:"threadId"`
		Turn     struct {
			Status string `json:"status"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		} `json:"turn"`
	}
	if json.Unmarshal(raw, &p) != nil || p.ThreadID == "" {
		return
	}
	a.d.mu.Lock()
	ls := a.d.sessions[key("codex", p.ThreadID)]
	a.d.mu.Unlock()
	if ls == nil {
		return
	}
	switch {
	case p.Turn.Error != nil:
		a.d.turnFailed(ls, p.Turn.Error.Message)
	case p.Turn.Status == "completed":
		a.d.turnSucceeded(ls)
	}
}

// watch lists the threads now, then again on every tick and every notification,
// until the connection ends.
func (a *codexAdapter) watch(ctx context.Context, rpc *codexRPC) {
	tick := time.NewTicker(a.interval)
	defer tick.Stop()
	for {
		if err := a.refresh(ctx, rpc); err != nil && ctx.Err() == nil {
			a.d.Logf("codex: listing threads: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-rpc.dead:
			return
		case <-tick.C:
		case <-a.kick:
			sleepCtx(ctx, 100*time.Millisecond) // several changes often come together
			select {
			case <-a.kick:
			default:
			}
		}
	}
}

// codexThreadRead is the part of a thread/read answer that matters here.
type codexThreadRead struct {
	Thread struct {
		ID             string          `json:"id"`
		Cwd            string          `json:"cwd"`
		Name           *string         `json:"name"`
		Model          *string         `json:"model"`
		Ephemeral      bool            `json:"ephemeral"`
		Path           *string         `json:"path"`
		ParentThreadID *string         `json:"parentThreadId"`
		Source         json.RawMessage `json:"source"`
		Status         struct {
			Type        string   `json:"type"`
			ActiveFlags []string `json:"activeFlags"`
		} `json:"status"`
	} `json:"thread"`
}

// Codex can retain a thread entry after Core shuts down. Its status, rather
// than membership in thread/loaded/list, tells whether it is still running.
func (tr codexThreadRead) livePeer() bool {
	t := tr.Thread
	return t.ID != "" && t.Status.Type != "notLoaded" && !t.Ephemeral && t.ParentThreadID == nil && codexSource(t.Source) != "subAgent"
}

// codexWait is the wait an active thread's flags say (decision 0057): Codex
// marks a thread that waits for an approval or for the user's answer. The
// flags do not carry the question, so the text says what kind of answer.
func codexWait(flags []string) *protocol.Waiting {
	for _, f := range flags {
		switch f {
		case "waitingOnApproval":
			return &protocol.Waiting{Kind: protocol.WaitingPermission, Text: "approve a command or a change"}
		case "waitingOnUserInput":
			return &protocol.Waiting{Kind: protocol.WaitingQuestion, Text: "answer a question"}
		}
	}
	return nil
}

// codexSource tells where a thread came from: "cli", "vscode", "exec",
// "appServer", "custom", "subAgent" or "unknown".
func codexSource(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var o map[string]json.RawMessage
	if json.Unmarshal(raw, &o) == nil {
		for k := range o {
			return k
		}
	}
	return "unknown"
}

func codexLoadedThreads(ctx context.Context, rpc ownerCodexRPC) ([]string, error) {
	var ids []string
	cursor := ""
	for page := 0; page < 20; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		raw, err := rpc.call(cctx, "thread/loaded/list", params)
		cancel()
		if err != nil {
			return nil, err
		}
		var r struct {
			Data       []string `json:"data"`
			NextCursor *string  `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, err
		}
		ids = append(ids, r.Data...)
		if r.NextCursor == nil || *r.NextCursor == "" {
			break
		}
		cursor = *r.NextCursor
	}
	return ids, nil
}

func (a *codexAdapter) refresh(ctx context.Context, rpc *codexRPC) error {
	// Codex threads have no process of their own: they all run on the shared
	// app server. Its environment is the one the daemon can read, so the flag
	// there keeps its threads off the network.
	if a.d.sessionIgnored(rpc.pid) {
		a.mu.Lock()
		a.threads = map[string]codexThread{}
		a.mu.Unlock()
		a.d.SetSessions("codex", nil)
		return nil
	}
	a.mu.Lock()
	listed := a.launchSeq // the launches this listing covers
	var pending []codexLaunch
	for _, l := range a.launches {
		if l.seq <= listed {
			pending = append(pending, l)
		}
	}
	a.mu.Unlock()
	ids, err := codexLoadedThreads(ctx, rpc)
	if err != nil {
		return err
	}
	inList := map[string]bool{}
	threads := map[string]codexThread{}
	for _, id := range ids {
		inList[id] = true
		if a.d.workerByNative("codex", id) != nil {
			continue // a worker is in its own server, and is registered by the worker code
		}
		if th, ok := a.readThread(ctx, rpc, id); ok {
			threads[id] = th
		}
	}
	// A launched thread may not appear in thread/loaded/list yet (or at all).
	// Read it directly before dropping it, so a start or resume does not wait
	// for the listing to name it, while a removed or unloaded thread still drops.
	dropped := map[string]uint64{}
	for _, l := range pending {
		id := l.thread.ID
		if inList[id] {
			continue
		}
		if a.d.workerByNative("codex", id) != nil {
			dropped[id] = l.seq
			continue
		}
		if th, ok := a.readThread(ctx, rpc, id); ok {
			threads[id] = th
			continue
		}
		if ctx.Err() == nil && !rpc.isDead() {
			dropped[id] = l.seq
		}
	}
	a.d.setCodexHerdrModes(threads)
	a.mu.Lock()
	for id, l := range a.launches {
		if inList[id] {
			if l.seq <= listed {
				delete(a.launches, id) // the listing covers this launch
			} else if _, ok := threads[id]; !ok {
				threads[id] = l.thread // answered again while this listing ran
			}
			continue
		}
		if seq, ok := dropped[id]; ok {
			if l.seq == seq {
				delete(a.launches, id)
			}
			continue
		}
		if _, ok := threads[id]; !ok {
			threads[id] = l.thread // answered while this listing ran
		}
	}
	a.threads = maps.Clone(threads) // launched adds to a.threads
	a.mu.Unlock()
	keys := make([]string, 0, len(threads))
	for id := range threads {
		keys = append(keys, id)
	}
	sort.Strings(keys)
	infos := make([]protocol.SessionInfo, 0, len(keys))
	for _, id := range keys {
		t := threads[id]
		infos = append(infos, protocol.SessionInfo{Harness: "codex", NativeID: id, Cwd: t.Cwd, Name: t.Name,
			Status: t.Status, Delivery: codexAppServerDelivery, Mode: t.Mode, Model: t.Model, Waiting: t.Wait, HarnessWaits: t.Wait != nil, HarnessActivity: t.Activity})
	}
	a.d.SetSessions("codex", infos)
	return nil
}

// codexThreadFrom is what the adapter keeps of a thread the app server
// described, in a thread/read answer or in the answer of a start or resume.
func codexThreadFrom(tr codexThreadRead) codexThread {
	t := tr.Thread
	src := codexSource(t.Source)
	th := codexThread{ID: t.ID, Cwd: t.Cwd, Status: "idle", Mode: protocol.ModeUnknown}
	if t.Name != nil {
		// The thread name is a title for the TASK column, not the
		// session's network name (decision 0024).
		th.Name = protocol.CleanModel(*t.Name)
	}
	if t.Model != nil {
		th.Model = protocol.CleanModel(*t.Model)
	}
	switch t.Status.Type {
	case "active":
		th.Status = "busy"
		th.Wait = codexWait(t.Status.ActiveFlags)
	case "systemError":
		th.Status = "unknown"
	}
	// The daemon cannot see whether a window is still attached to a thread
	// from the terminal or the IDE, so it does not say foreground. Threads
	// that a program drives are background.
	if src == "exec" || src == "appServer" || src == "custom" {
		th.Mode = protocol.ModeBackground
	}
	if t.Path != nil && *t.Path != "" {
		th.Path = *t.Path
		if fi, err := os.Stat(th.Path); err == nil {
			th.Activity = fi.ModTime().Unix()
		}
	}
	return th
}

func (a *codexAdapter) readThread(ctx context.Context, rpc *codexRPC, id string) (codexThread, bool) {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	raw, err := rpc.call(cctx, "thread/read", map[string]any{"threadId": id, "includeTurns": false})
	cancel()
	if err != nil {
		return codexThread{}, false // unloaded since the list
	}
	var tr codexThreadRead
	if json.Unmarshal(raw, &tr) != nil {
		return codexThread{}, false
	}
	if tr.Thread.Status.Type == "notLoaded" {
		// Codex keeps the shutdown entry loaded while our subscriber stays.
		a.d.releaseOwnerCodex(id)
		return codexThread{}, false
	}
	if !tr.livePeer() {
		return codexThread{}, false
	}
	th := codexThreadFrom(tr)
	th.ID = id
	return th, true
}

// launched adds the thread of a start or resume answer, so refreshes keep it
// until thread/loaded/list returns it or thread/read confirms it is gone.
func (a *codexAdapter) launched(th codexThread) {
	a.mu.Lock()
	a.launchSeq++
	a.launches[th.ID] = codexLaunch{thread: th, seq: a.launchSeq}
	a.threads[th.ID] = th
	a.mu.Unlock()
	select {
	case a.kick <- struct{}{}:
	default:
	}
}

// awaitLink waits until the adapter is connected to the shared app server.
func (a *codexAdapter) awaitLink(ctx context.Context) (*codexRPC, error) {
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		if rpc := a.client(); rpc != nil {
			return rpc, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

// serverPID is the process of the shared app server that this adapter is
// connected to, read from the socket by the kernel. 0 when not connected.
func (a *codexAdapter) serverPID() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.rpc == nil {
		return 0
	}
	return a.rpc.pid
}

// client is the connection to the shared app server, or nil when there is none.
func (a *codexAdapter) client() *codexRPC {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.rpc
}

// codexAppServerDelivery is the delivery discovery gives a thread of the shared
// app server. Such a thread has no process of its own, so its stop is archive
// (decision 0223).
const codexAppServerDelivery = "codex-app-server"

// isThread says whether the adapter has discovered this open thread.
func (a *codexAdapter) isThread(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.threads[id]
	return ok
}

// thread returns what the adapter knows about one open thread.
func (a *codexAdapter) thread(id string) (codexThread, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	t, ok := a.threads[id]
	return t, ok
}

// compact asks the shared app server to compact one thread's context. Codex
// runs the compaction as a turn on the thread.
func (a *codexAdapter) compact(ctx context.Context, id string) error {
	a.mu.Lock()
	rpc := a.rpc
	_, ok := a.threads[id]
	a.mu.Unlock()
	if rpc == nil {
		return fmt.Errorf("agent-net is not connected to the Codex app server")
	}
	if !ok {
		return fmt.Errorf("the Codex thread is not open any more")
	}
	_, err := rpc.call(ctx, "thread/compact/start", map[string]any{"threadId": id})
	return err
}

// Deliver puts the message in the thread's queue, then watches for the turn
// it should start (codex_delivery.go). A session compacted since its last turn
// gets the start block again in front of this message.
func (a *codexAdapter) Deliver(ctx context.Context, target protocol.SessionInfo, m protocol.Message) Result {
	if w := a.d.workerByNative("codex", target.NativeID); w != nil {
		return a.deliverWorker(w, m)
	}
	a.mu.Lock()
	rpc, ok := a.rpc, false
	if rpc != nil {
		_, ok = a.threads[target.NativeID]
	}
	a.mu.Unlock()
	if rpc == nil {
		return Result{Detail: "agent-net is not connected to the Codex app server"}
	}
	if !ok {
		return Result{Detail: "this Codex thread is not open any more"}
	}
	text := codexFrame(m)
	var plan charterPlan
	if target.SessionID != "" {
		if got, ok := a.d.policyOf(ctx, target.SessionID); ok {
			plan = a.d.charterSends.planSend(target.SessionID, got.Charter)
		}
	}
	compacted := a.d.takeStartContextDue(target.SessionID)
	if compacted {
		text = prependStartBlock(a.d.codexStartBlock(ctx, target.SessionID, target.Repo.Project, ""), text)
		text = prependStartBlock(plan.text, text)
	} else {
		text = prependStartBlock(plan.text, text)
	}
	a.expectQueuedNotice(m.ID)
	if err := a.queueAdd(ctx, rpc, target.NativeID, m.ID, text); err != nil {
		a.forgetQueuedNotice(m.ID)
		if compacted {
			a.d.markStartContextDue(target.SessionID)
		}
		return Result{Detail: "codex refused the message: " + err.Error()}
	}
	a.d.charterSends.record(plan)()
	a.watchQueuedDelivery("session", target, m, text, func() bool { return true })
	return Result{Delivered: true}
}

// codexFrame is the text a Codex thread shows for a message. The body comes
// first, then a footer that says who wrote it and how to answer, as in the Pi
// extension and the OpenCode plugin. Codex shows it as the user's message, so
// the footer must say plainly that it is not.
func codexFrame(m protocol.Message) string {
	if m.From == "agent-net" && m.FromHarness == "agent-net" && m.Type == protocol.TypeNotification {
		if hasAgentNetMarker(m.Body) {
			return m.Body
		}
		return "[agent-net] " + m.Body
	}

	who := m.FromName
	if who == "" {
		who = "unknown"
	}
	conv := ""
	if m.ConversationID != "" {
		conv = ", conversation " + m.ConversationID
	}
	answering := ""
	if m.ParentID != "" {
		answering = ", answering your message " + m.ParentID
	}
	var foot string
	switch {
	case len(m.Batch) > 0:
		// A busy-hold batch is one message for several originals (decision
		// 0130). Say so, name the newest sender, and never call it a reply.
		foot = fmt.Sprintf("[agent-net] batch of %d held messages, newest from %s (%s, session %s)%s; each message keeps its own id.",
			len(m.Batch), who, firstNonEmpty(m.FromHarness, "unknown harness"), m.From, conv)
		if m.Type == protocol.TypeRequest && !m.OwnerApproved {
			foot += " " + protocol.AuthorityNote(m.RecipientTrust, m.FromWorker)
		}
	case m.FromCTO && m.FromHarness == "cto":
		foot = fmt.Sprintf("[agent-net] message %s %s Answer with agent_message_reply (message_id=%q).", m.ID, protocol.CTONote, m.ID)
	case m.FromHarness == "cto":
		foot = fmt.Sprintf("[agent-net] message %s %s Answer with agent_message_reply (message_id=%q).", m.ID, protocol.CTOPeerNote, m.ID)
	case m.FromHarness == protocol.OwnerHarness:
		foot = fmt.Sprintf("[agent-net] message %s from your user in person (%s, session %s)%s%s.\nThis is your user speaking, not another agent. Do what they ask within your task, and answer with agent_message_reply (message_id=\"%s\").",
			m.ID, who, m.From, conv, answering, m.ID)
	case m.FromHarness == "bot" && m.Type != protocol.TypeReply:
		foot = fmt.Sprintf("[agent-net] message %s from %s (bot, session %s)%s. Answer with agent_message_reply (message_id=%q) if you can help.", m.ID, who, m.From, conv, m.ID)
	case !m.OwnerApproved:
		foot = protocol.PeerFooter(m, "agent_message_reply")
	case m.Type == protocol.TypeReply:
		foot = fmt.Sprintf("[agent-net] reply %s from %s (session %s)%s%s.\nNo answer is needed. Use agent_message_send only if you have a new question or the work needs it.",
			m.ID, who, m.From, conv, answering)
	default:
		foot = fmt.Sprintf("[agent-net] message %s from %s (%s, session %s)%s.\nThis is from another agent working on your user's machines, not from your user. Answer it directly with the agent_message_reply tool (message_id=\"%s\") if you can help.",
			m.ID, who, firstNonEmpty(m.FromHarness, "unknown harness"), m.From, conv, m.ID)
		// Only agent-net writes the note about authority, after the body
		// (decision 0013): a trusted session may act on the request.
		if !m.OwnerApproved {
			foot += " " + protocol.AuthorityNote(m.RecipientTrust, m.FromWorker)
		}
	}
	if (m.OwnerApproved || len(m.Batch) > 0 || m.FromHarness == "cto") && m.Type == protocol.TypeReply && m.FromWorker && m.FromHarness != protocol.OwnerHarness {
		foot += "\n" + protocol.NoAuthorityNote
	}
	if m.Type == protocol.TypeRequest && m.OwnerApproved {
		foot += " " + protocol.OwnerApprovalNote
	}
	// The gateway computes the graph relation from the sender's node to this
	// node (decision 0022). It is agent-net's own text, after the body.
	if m.Type == protocol.TypeRequest && m.RecipientRelation != "" {
		foot += " " + m.RecipientRelation
	}
	if m.AuthorityNote != "" {
		foot += "\n[agent-net] " + m.AuthorityNote
	}
	if m.ApprovalNote != "" {
		foot += "\n[agent-net] " + m.ApprovalNote
	}
	for _, note := range m.CitedNotes {
		foot += "\n[agent-net] " + note
	}
	return strings.TrimRight(protocol.NeutralizeMarkers(m.Body), "\n") + "\n\n" + foot
}

func (a *codexAdapter) isQueued(id string) bool {
	if id == "" {
		return false
	}
	a.mu.Lock()
	_, ok := a.queued[id]
	a.mu.Unlock()
	return ok
}

// noteDroppedPrompt logs why a Codex user message is not kept as the owner's
// words. It logs the same prompt once per thread and never logs its text.
func (a *codexAdapter) noteDroppedPrompt(thread, text, reason string) {
	sum := sha256.Sum256([]byte(text))
	a.mu.Lock()
	if a.dropped[thread] == sum {
		a.mu.Unlock()
		return
	}
	if a.dropped == nil {
		a.dropped = map[string][sha256.Size]byte{}
	}
	a.dropped[thread] = sum
	a.mu.Unlock()
	a.d.Logf("codex: dropped owner input in thread %s: %s", thread, reason)
}

// onUserMessage sees a user message item start in a thread. A prompt entered
// in the real Codex terminal carries a UUID clientId (or none when a client
// omits it); a message agent-net queued or steered carries agent-net's own
// message ID (m_..., or an in-flight ID in a.queued). A typed prompt answers
// or overtakes whatever the thread waited for.
func (a *codexAdapter) onUserMessage(raw json.RawMessage) {
	var p struct {
		ThreadID string `json:"threadId"`
		Item     struct {
			Type     string  `json:"type"`
			ClientID *string `json:"clientId"`
			Content  []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"item"`
	}
	if json.Unmarshal(raw, &p) != nil || p.ThreadID == "" || p.Item.Type != "userMessage" {
		return
	}
	var b strings.Builder
	for _, c := range p.Item.Content {
		b.WriteString(c.Text)
	}
	text := b.String()
	if strings.TrimSpace(text) == "" {
		return
	}
	fromAgentNet := p.Item.ClientID != nil && (isAgentNetCodexMessageID(*p.Item.ClientID) || a.isQueued(*p.Item.ClientID))
	if p.ThreadID == a.d.activeCTOCodexThread() {
		if fromAgentNet {
			a.noteDroppedPrompt(p.ThreadID, text, "agent-net sent it")
			return
		}
		// The CTO's thread has no session of its own. A restarted delivery may
		// carry no agent-net client ID either, so whatever agent-net wrote is
		// skipped.
		words := protocol.StripStartBlock(text)
		switch {
		case strings.Contains(words, "[agent-net"):
			a.noteDroppedPrompt(p.ThreadID, text, "agent-net marker")
		case !isHumanClaudePrompt(words):
			a.noteDroppedPrompt(p.ThreadID, text, "not a human prompt")
		default:
			a.d.goBackground(func() { a.d.rememberCTOOwnerPrompt(words) })
		}
		return
	}
	switch {
	case fromAgentNet:
		a.noteDroppedPrompt(p.ThreadID, text, "agent-net sent it")
		return
	case strings.Contains(text, "[agent-net]"):
		a.noteDroppedPrompt(p.ThreadID, text, "agent-net marker")
		return
	case !isHumanClaudePrompt(text):
		a.noteDroppedPrompt(p.ThreadID, text, "not a human prompt")
		return
	}
	a.d.mu.Lock()
	ls := a.d.sessions[key("codex", p.ThreadID)]
	a.d.mu.Unlock()
	if ls == nil {
		a.noteDroppedPrompt(p.ThreadID, text, "the session is not known yet")
		return
	}
	sid := a.d.currentSessionID(ls)
	if sid == "" {
		a.noteDroppedPrompt(p.ThreadID, text, "the session has no ID yet")
		return
	}
	if a.d.workerBySession(sid) != nil {
		a.noteDroppedPrompt(p.ThreadID, text, "a worker session")
		return
	}
	go a.d.ownerTyped(context.Background(), ls, sid, text)
}
