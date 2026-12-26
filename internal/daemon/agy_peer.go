package daemon

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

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
	// kept are the last SessionInfo of each live conversation a pass skipped,
	// so a second skip in a row does not drop it. They stay out of peers, so
	// nothing is typed into a pane the pass lost. Guarded by mu.
	kept    map[string]protocol.SessionInfo
	pending map[string][]protocol.Message
	saved   map[string]agyMainRow // rows in the state database; guarded by refreshMu
	owner   agyOwnerInputs
	// typed are the messages typed into an idle pane, per conversation, whose
	// turn no hook has shown yet. Guarded by mu.
	typed map[string][]agyTypedMsg
	// skew moves the adapter's clock forward, in nanoseconds. Tests set it to
	// make a typed turn overdue without waiting.
	skew atomic.Int64
	// checkMu makes one checkTurn at a time, so two passes cannot both give
	// back the same turn and type its message twice.
	checkMu sync.Mutex
	// typeMu makes one typing pass at a time. A message is off the queue while
	// its pass claims the session's turn, and a hook that comes then does not
	// see it. A pass that finds another one typing leaves the queue to it.
	typeMu sync.Mutex
	// moves are the conversations agy's /new left behind, by native ID, and
	// their move to the new conversation's session at the gateway. Guarded by
	// mu.
	moves map[string]*agyMove
	// held is why typing into each conversation is held, so a reason is logged
	// and reported when it changes, not on every pass. Guarded by mu.
	held map[string]string
	// rechecks are the scheduled pane reads of the conversations whose
	// messages wait for their screen to let them in. Guarded by mu.
	rechecks map[string]*agyRecheck
	// ctx is the adapter's run context: a scheduled read stops at daemon stop.
	ctx context.Context
	// noRow is when a conversation was first seen without a summary row, so
	// registering it can wait for the row (agySummaryWait). Guarded by
	// refreshMu.
	noRow map[string]time.Time
	// subagents are the registered conversations agy's data later named as
	// subagents, and their release at the gateway. Guarded by mu.
	subagents map[string]*agyMove
	// rows is the last summaries read that worked. agy writes its summaries
	// database all the time, and a read can fail meanwhile; a failed read
	// must not forget which conversations are subagents. Guarded by mu.
	rows map[string]agySummary
}

// agyMove is one conversation another conversation took the process of.
type agyMove struct {
	newNative  string
	tries      int
	busy, done bool
}

// agyRecheck is one conversation's scheduled pane read, made while its
// messages wait. wait grows as the wait lasts; waiting says a read is already
// scheduled. gen makes a read that a later arm replaced do nothing.
type agyRecheck struct {
	wait    time.Duration
	waiting bool
	gen     int64
}

// agyMoveTries is how many discovery passes ask the gateway to move a
// replaced conversation's work. The first can come before the gateway has
// the old session offline; a later pass then succeeds.
const agyMoveTries = 3

// agySummaryWait is how long a conversation that no summary row names yet
// waits before it registers. agy writes a subagent's row, with its parent,
// after the first hook, so a conversation seen at once could be a subagent.
// A main conversation that has no row after the wait registers; the release of
// a subagent that shows its parent later is in releaseSubagents.
const agySummaryWait = time.Second

// agyTurnConfirm is how long a prompt agent-net took may wait for the hook of
// the turn it starts before the daemon reads the pane again. agy sends
// PreInvocation within a second or two of a submitted prompt.
const agyTurnConfirm = 15 * time.Second

// agyRecheckFirst is how soon a session whose message waits reads its pane
// again, and agyRecheckMax the longest it waits between reads while the wait
// lasts. A draft the owner clears, a working screen that finishes and a herdr
// that comes back send no hook, so without this read the message waits for the
// owner to type.
const (
	agyRecheckFirst = 2 * time.Second
	agyRecheckMax   = 30 * time.Second
)

// agyInterruptedSettle is how long the newer conversation of an agy process
// must rest before an older one that never reported its end is closed. A
// parent waiting for a subagent reports again within seconds of the
// subagent's end.
const agyInterruptedSettle = time.Minute

// now is the adapter's clock.
func (a *agyAdapter) now() time.Time { return time.Now().Add(time.Duration(a.skew.Load())) }

// agyTypedMsg is one message typed into an idle pane. A row loaded after a
// daemon restart has only the message ID until the gateway sends the message
// again; known says whether m holds the whole message.
type agyTypedMsg struct {
	m     protocol.Message
	known bool
	at    time.Time
}

// agyTypedDetail is the delivery detail while a typed message waits for the
// hook of the turn it started. The gateway keeps the message as dispatched, so
// it is not lost if the text started no turn.
const agyTypedDetail = "typed into herdr; waiting for the turn to start"

// agyWaitingDetail is the delivery detail of a message that waits for the hook
// of a turn, with nothing wrong.
const agyWaitingDetail = "waiting for the session's next turn"

// Why a message for an idle session is not typed. Each is its delivery detail.
const (
	agyHoldControlChars = "waiting: the message has control characters that cannot be typed"
	agyHoldNoPane       = "waiting: no pane of agent-net's herdr runs this session"
	agyHoldHerdr        = "waiting: herdr did not answer"
	agyHoldBackground   = "waiting: agy is not in the foreground of its pane"
	agyHoldProcess      = "waiting: the last Stop hook is from another agy process"
	agyHoldScreen       = "waiting: cannot read the pane's screen"
	agyHoldDraft        = "waiting: the input box shows a draft"
	agyHoldNoBox        = "waiting: no input box on the screen"
	agyHoldWorking      = "waiting: the screen shows agy working"
)

// agyHold is why typing is held. why is the delivery detail, empty when nothing
// holds it. note, when set, is what the log says instead, with what only the
// log needs.
type agyHold struct{ why, note string }

func newAgyAdapter(d *Daemon) *agyAdapter {
	a := &agyAdapter{d: d, summaries: d.cfg.AgySummaries, kick: make(chan struct{}, 1), peers: map[string]protocol.SessionInfo{}, kept: map[string]protocol.SessionInfo{}, pending: map[string][]protocol.Message{}, saved: map[string]agyMainRow{},
		typed: map[string][]agyTypedMsg{}, held: map[string]string{}, moves: map[string]*agyMove{}, noRow: map[string]time.Time{}, subagents: map[string]*agyMove{}, rechecks: map[string]*agyRecheck{}}
	// loadAgyMains ran first: every event now is a row of the state database.
	d.mu.Lock()
	for id, e := range d.agyEvents {
		a.saved[id] = agyMainOf(id, e)
	}
	restored := len(d.agyEvents) > 0
	d.mu.Unlock()
	a.loadTyped()
	if restored {
		a.wake()
	}
	return a
}
func (a *agyAdapter) Harness() string { return "agy" }
func (a *agyAdapter) Start(ctx context.Context, _ Host) error {
	a.ctx = ctx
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

// agyEventSkip says why a recorded conversation is not registered as a main
// session, or "" and the process folder when it is. It is the one place for
// these checks, so a start that waits for a conversation can name the check
// that held it back.
func (d *Daemon) agyEventSkip(id string, e antigravityEvent, sum agySummary) (cwd, reason string) {
	if e.StartAnchored && e.StartRef != "" {
		if e.PID > 1 && e.ProcessStart != "" && agyProcessStart(e.PID) != e.ProcessStart {
			return "", fmt.Sprintf("process %d is not the one recorded", e.PID)
		}
	} else {
		switch {
		case !e.Started || e.PID <= 1:
			return "", "no agy process is recorded for it"
		case !agyProcess(e.PID):
			return "", fmt.Sprintf("process %d is not agy", e.PID)
		case e.ProcessStart == "" || agyProcessStart(e.PID) != e.ProcessStart:
			return "", fmt.Sprintf("process %d is not the one recorded", e.PID)
		}
	}
	var why string
	if cwd, why = d.agyEventFolder(id, e); why != "" {
		return "", why
	}
	switch {
	case d.agyWorkerConversation(id) || (e.PID > 1 && d.workerForPeer(e.PID) != nil):
		return "", "it belongs to a worker"
	case sum.subagent():
		return "", "it is a subagent conversation" + sum.ofParent()
	}
	return cwd, ""
}

// agyEventLive reports whether the recorded event's process is still running.
// Start-anchored events may carry a non-agy anchor PID or no PID at all when
// agyAncestor returned 0 on macOS.
func agyEventLive(e antigravityEvent) bool {
	if e.StartAnchored && e.StartRef != "" {
		if e.PID <= 1 || e.ProcessStart == "" {
			return e.Started
		}
		return agyProcessStart(e.PID) == e.ProcessStart
	}
	return agyMainLive(e.PID, e.ProcessStart)
}

// agyBinaryName reports whether path's base name is an Antigravity CLI binary.
// On macOS the running process is named "antigravity".
func agyBinaryName(path string) bool {
	base := filepath.Base(path)
	return base == "agy" || base == "antigravity"
}

func agyProcess(pid int) bool {
	if args := processArgs(pid); len(args) > 0 {
		return agyArgs(args)
	}
	// Fall back to the kernel process name when kern.procargs2/cmdline is
	// unavailable (for example sysctl refusal on macOS).
	return agyBinaryName(osProcessName(pid))
}

// agyArgs says whether a command line is agy's.
func agyArgs(args []string) bool {
	if len(args) == 0 {
		return false
	}
	if agyBinaryName(args[0]) {
		return true
	}
	// agy may be launched by node with its script as argv[1].
	return len(args) > 1 && (filepath.Base(args[0]) == "node" || filepath.Base(args[0]) == "nodejs") && agyBinaryName(args[1])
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

// agyHookParent returns the first non-shell parent above pid for liveness when
// agyAncestor returns 0. It never returns pid itself because hook processes exit
// immediately.
func agyHookParent(pid int) int {
	p := pid
	for depth := 0; depth < 8 && p > 1; depth++ {
		parent, err := processParentPID(p)
		if err != nil || parent <= 1 {
			return 0
		}
		p = parent
		name := ""
		if args := processArgs(p); len(args) > 0 {
			name = filepath.Base(args[0])
		} else {
			name = filepath.Base(osProcessName(p))
		}
		switch name {
		case "sh", "bash", "zsh", "dash", "fish":
			continue
		}
		return p
	}
	return 0
}

// agyProcessParentChain formats a short diagnostic chain of parent PIDs and
// names when agyAncestor returns 0.
func agyProcessParentChain(pid, maxDepth int) string {
	var parts []string
	p := pid
	for depth := 0; depth < maxDepth && p > 1; depth++ {
		name := ""
		if args := processArgs(p); len(args) > 0 {
			name = filepath.Base(args[0])
		} else if n := osProcessName(p); n != "" {
			name = n + "(comm)"
		} else {
			name = "?"
		}
		parts = append(parts, strconv.Itoa(p)+":"+name)
		parent, err := processParentPID(p)
		if err != nil {
			parts = append(parts, "err("+err.Error()+")")
			break
		}
		if parent == p || parent <= 0 {
			break
		}
		p = parent
	}
	return strings.Join(parts, "->")
}

// agyFolderSeam replaces the folder read for tests. It is atomic because the
// adapter's goroutine reads the folder while a test swaps the seam.
var agyFolderSeam atomic.Pointer[func(pid int) string]

// agyFolderRead reads the folder an agy process runs in. On a Mac that is lsof,
// which can take longer than its limit under load, so an empty read means the
// folder is unknown, not that the process runs nowhere.
func agyFolderRead(pid int) string {
	if read := agyFolderSeam.Load(); read != nil {
		return (*read)(pid)
	}
	return agyProcessCwd(pid)
}

// agyEventFolder is the folder a recorded agy process runs in, or why it has
// none. A read that works must be one of the hook's workspace paths. A read that
// fails says nothing about the folder, so the folder the session already has
// stands, or else the hook's first absolute path, until a read works.
func (d *Daemon) agyEventFolder(id string, e antigravityEvent) (cwd, why string) {
	if e.PID > 1 {
		if read := agyFolderRead(e.PID); read != "" {
			if cwd = agyInWorkspaces(read, e.WorkspacePaths); cwd != "" {
				return cwd, ""
			}
			// A start-anchored event may use a shared server or wrapper whose
			// cwd differs from the workspace reported by the hook.
			if !e.StartAnchored {
				return "", fmt.Sprintf("process %d runs in %q, which is none of %q", e.PID, read, e.WorkspacePaths)
			}
		}
	}
	if cwd = d.agyKeptFolder(id, e.PID); cwd == "" {
		cwd = agyHookFolder(e.WorkspacePaths)
	}
	if cwd == "" {
		return "", fmt.Sprintf("process %d has no readable folder, and its hooks name none", e.PID)
	}
	return cwd, ""
}

// agyKeptFolder is the folder the registered session of conversation id has,
// when that session is the process pid.
func (d *Daemon) agyKeptFolder(id string, pid int) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if ls := d.sessions[key("agy", id)]; ls != nil && ls.info.PID == pid {
		return ls.info.Cwd
	}
	return ""
}

// agyHookFolder is the first absolute workspace path a hook named.
func agyHookFolder(paths []string) string {
	for _, p := range paths {
		if filepath.IsAbs(p) {
			return agyResolvedFolder(p)
		}
	}
	return ""
}

// agyResolvedFolder is a workspace path the way a process folder reads it: clean,
// with symlinks resolved when the path exists.
func agyResolvedFolder(p string) string {
	clean := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return resolved
	}
	return clean
}

// agyInWorkspaces is the folder read, cleaned, when it is one of paths, or "".
func agyInWorkspaces(read string, paths []string) string {
	if read == "" {
		return ""
	}
	cwd := filepath.Clean(read)
	for _, p := range paths {
		if filepath.IsAbs(p) && agyResolvedFolder(p) == cwd {
			return cwd
		}
	}
	return ""
}

// agyRefusesFolder says whether a process runs in a folder that none of paths
// names. A read that fails refuses nothing: see agyEventFolder.
func agyRefusesFolder(pid int, paths []string) bool {
	read := agyFolderRead(pid)
	return read != "" && agyInWorkspaces(read, paths) == ""
}
func (a *agyAdapter) has(id string, pid int) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	p, ok := a.peers[id]
	return ok && p.PID == pid
}

// summariesData is agy's summary rows. When a read fails it is the last read
// that worked, and fresh is false.
func (a *agyAdapter) summariesData() (rows map[string]agySummary, fresh bool) {
	rows, ok := a.readSummaries()
	a.mu.Lock()
	defer a.mu.Unlock()
	if ok {
		a.rows = rows
		return rows, true
	}
	return a.rows, false
}

// summaryOf is agy's summary row of one conversation.
func (a *agyAdapter) summaryOf(id string) agySummary {
	rows, _ := a.summariesData()
	return rows[id]
}

// readSummaries tolerates databases from different agy versions with missing
// optional columns. It never creates a database or changes agy's files. ok is
// false when the database is there but could not be read; no database at all
// is a read of no rows.
func (a *agyAdapter) readSummaries() (result map[string]agySummary, ok bool) {
	result = map[string]agySummary{}
	if a.summaries == "" {
		return result, true
	}
	if _, err := os.Stat(a.summaries); err != nil {
		return result, true
	}
	u := url.URL{Scheme: "file", Path: a.summaries}
	db, err := sql.Open("sqlite", u.String()+"?mode=ro&_pragma=busy_timeout(100)")
	if err != nil {
		return result, false
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	columns := map[string]bool{}
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(conversation_summaries)`)
	if err != nil {
		return result, false
	}
	for rows.Next() {
		var n, notnull, pk int
		var name, typ string
		var def any
		if rows.Scan(&n, &name, &typ, &notnull, &def, &pk) == nil {
			columns[name] = true
		}
	}
	if rows.Err() != nil {
		rows.Close()
		return result, false
	}
	rows.Close()
	if !columns["conversation_id"] {
		return result, false
	}
	title, parent, depth := "''", "''", "0"
	if columns["nesting_depth"] {
		depth = "COALESCE(nesting_depth,0)"
	}
	if columns["title"] {
		title = "COALESCE(title,'')"
	}
	if columns["parent_conversation_id"] {
		parent = "COALESCE(parent_conversation_id,'')"
	}
	rows, err = db.QueryContext(ctx, `SELECT conversation_id, `+title+`, `+parent+`, `+depth+` FROM conversation_summaries`)
	if err != nil {
		return result, false
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var s agySummary
		if rows.Scan(&id, &s.title, &s.parent, &s.depth) == nil {
			result[id] = s
		}
	}
	if rows.Err() != nil {
		return result, false
	}
	return result, true
}

// agySummary is the part of agy's summary row that discovery reads. agy marks a
// subagent three ways in one row: parent_conversation_id, nesting_depth above
// 0, and an agent_name such as "self". In agy's own data they always come
// together. The parent and the depth decide here: they say what the
// conversation is, where agent_name only says which kind of subagent.
type agySummary struct {
	title, parent string
	depth         int
}

func (s agySummary) subagent() bool { return s.parent != "" || s.depth > 0 }

func (s agySummary) ofParent() string {
	if s.parent == "" {
		return ""
	}
	return " of " + s.parent
}

func (a *agyAdapter) refresh() {
	// Typing and reading a pane call herdr, so they run after the refresh lock
	// is released.
	waiting, due := a.refreshSessions()
	a.moveReplaced()
	a.releaseSubagents()
	for _, peer := range due {
		a.checkTurn(peer)
	}
	for _, peer := range waiting {
		if typed, hold := a.typeQueued(peer, false); !typed {
			a.noteHold(peer, hold, "")
		}
	}
}

// refreshSessions registers the live sessions. It returns the idle ones that
// have messages waiting, and the ones whose typed turn is overdue.
func (a *agyAdapter) refreshSessions() (waiting, due []protocol.SessionInfo) {
	a.refreshMu.Lock()
	defer a.refreshMu.Unlock()
	d := a.d
	summaries, fresh := a.summariesData()
	a.pruneHolders()
	a.failOver(summaries)
	events := a.events()
	now := a.now()
	var infos, kept []protocol.SessionInfo
	for id, e := range events {
		sum, haveRow := summaries[id]
		cwd, skip := d.agyEventSkip(id, e, sum)
		if sum.subagent() {
			a.noteSubagent(id)
		}
		if skip == "" {
			// A pane agent-net opened for a start carries that start's ID. Claim
			// the conversation agy created before waiting on the summaries row,
			// so an unreadable or late summaries database cannot block a start.
			d.claimAgyStart(e.StartRef, id, cwd)
		}
		if skip != "" || a.waitForRow(id, haveRow, fresh, now) {
			// A skipped live process is still this session, but no peer: nothing
			// is typed into a pane this pass lost. What an earlier skipped pass
			// kept holds it, so a second skip in a row does not drop it.
			a.mu.Lock()
			old, ok := a.peers[id]
			if !ok {
				old, ok = a.kept[id]
			}
			a.mu.Unlock()
			if ok && agyEventLive(e) && !sum.subagent() {
				kept = append(kept, old)
			}
			continue
		}
		// A Stop with fullyIdle false means the main loop finished while
		// background work, such as subagents, still runs. The main prompt is
		// idle then, so the session is idle and its waiting messages can be
		// typed. agyTurnStarted covers the turn such a typed message starts.
		status := "unknown"
		switch e.Event {
		case "PreInvocation", agyTurnStarted:
			status = "busy"
		case "Stop":
			status = "idle"
		}
		name := strings.TrimSpace(summaries[id].title)
		if name == "" {
			name = filepath.Base(cwd)
		}
		infos = append(infos, protocol.SessionInfo{Harness: "agy", NativeID: id, PID: e.PID, Cwd: cwd, Name: name, Status: status, Delivery: "agy-hook", LastActive: e.Time.Unix()})
	}
	for id := range a.noRow {
		if _, ok := events[id]; !ok {
			delete(a.noRow, id)
		}
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].NativeID < infos[j].NativeID })
	shown := d.agyShown(summaries)
	infos, replaced := agyCurrentConversations(infos, events, shown, now)
	for i := range infos {
		infos[i].Warning = a.warnHolders(infos[i].NativeID, infos[i].PID, shown)
	}
	agyMarkReplaces(infos, replaced, events)
	// The mode follows the herdr window within this same pass, so attaching
	// or detaching a window is visible before the next tick.
	d.setAgyModes(infos)
	a.endInterrupted(replaced, events)
	unmoved := a.noteReplaced(replaced, events)
	peers := map[string]protocol.SessionInfo{}
	registered := map[string]bool{}
	for _, info := range infos {
		peers[info.NativeID] = info
		registered[info.NativeID] = true
	}
	// An unmoved conversation stays saved, so a restart does not forget it.
	for _, id := range unmoved {
		registered[id] = true
	}
	a.saveAgyMains(events, registered, func(id string) bool {
		return replaced[id] != "" || summaries[id].subagent() || d.agyWorkerConversation(id)
	})
	a.mu.Lock()
	a.peers = peers
	// Only this pass's skips stay kept: one whose process is gone, or that
	// reappears in peers, is no longer carried.
	a.kept = make(map[string]protocol.SessionInfo, len(kept))
	for _, info := range kept {
		a.kept[info.NativeID] = info
	}
	for _, info := range infos {
		if info.Status == "idle" && len(a.pending[info.NativeID]) > 0 {
			waiting = append(waiting, info)
		}
		if a.turnDue(info.NativeID, events[info.NativeID], now) {
			due = append(due, info)
		}
	}
	a.mu.Unlock()
	// A session this pass skipped stays registered while its process lives.
	infos = append(infos, kept...)
	d.SetSessions("agy", infos)
	return waiting, due
}

// waitForRow says whether a conversation that no summary row names yet must
// wait before it registers (agySummaryWait). One that registered before, or
// whose row exists, does not wait; nor does any when no summaries database is
// set. The timer wakes the discovery when the wait ends, so a main
// conversation without a row is not left for the next tick. When the read
// failed (fresh is false), a missing row says nothing, so a new conversation
// waits for a read that works.
func (a *agyAdapter) waitForRow(id string, haveRow, fresh bool, now time.Time) bool {
	if _, saved := a.saved[id]; haveRow || saved || a.summaries == "" {
		delete(a.noRow, id)
		return false
	}
	if !fresh {
		return true
	}
	since, seen := a.noRow[id]
	if !seen {
		a.noRow[id] = now
		time.AfterFunc(agySummaryWait, a.wake)
		return true
	}
	return now.Sub(since) < agySummaryWait
}

// agySubagentTries is how many discovery passes ask the gateway to release a
// subagent that was registered. The first can come before the gateway knows
// the session.
const agySubagentTries = 12

// noteSubagent queues the release of a conversation agy's data names as a
// subagent when it was registered as a main session before.
func (a *agyAdapter) noteSubagent(id string) {
	if _, saved := a.saved[id]; !saved && a.d.SessionID("agy", id) == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.subagents[id] == nil {
		a.subagents[id] = &agyMove{}
	}
}

// releaseSubagents takes back each registered subagent at the gateway: it
// goes offline and archived, and a lead seat it took is released. It runs
// outside every lock, because it calls the gateway.
func (a *agyAdapter) releaseSubagents() {
	var jobs []string
	a.mu.Lock()
	for id, mv := range a.subagents {
		if !mv.done && !mv.busy {
			mv.busy = true
			jobs = append(jobs, id)
		}
	}
	a.mu.Unlock()
	for _, id := range jobs {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		released, err := a.releaseSubagent(ctx, id)
		cancel()
		if err != nil {
			a.d.Logf("agy: cannot release subagent conversation %s: %v", id, err)
		}
		a.mu.Lock()
		mv := a.subagents[id]
		mv.busy, mv.tries = false, mv.tries+1
		mv.done = released || mv.tries >= agySubagentTries
		a.mu.Unlock()
		if released {
			a.d.Logf("agy: conversation %s is a subagent; its session is archived and holds no lead seat", id)
		}
	}
}

// releaseSubagent asks the gateway for the sessions of the conversation, as a
// daemon that restarted since never registered them, and archives each.
func (a *agyAdapter) releaseSubagent(ctx context.Context, native string) (released bool, err error) {
	raw, err := a.d.call(ctx, "query.agents", protocol.QueryAgents{Harness: "agy"})
	if err != nil {
		return false, err
	}
	var page protocol.AgentsResult
	if err := json.Unmarshal(raw, &page); err != nil {
		return false, err
	}
	for _, v := range page.Agents {
		if v.NodeID != a.d.cfg.NodeID || v.NativeID != native {
			continue
		}
		if _, err := a.d.call(ctx, "session.remove", protocol.SessionRemove{SessionID: v.SessionID, Subagent: true}); err != nil {
			return false, err
		}
		a.d.recordSessionEnd(v.SessionID)
		released = true
	}
	return released, nil
}

// agyAtRest says whether a conversation's last hook leaves its prompt free: a
// fully idle Stop, or a prompt agent-net took.
func agyAtRest(e antigravityEvent) bool {
	return e.Event == "Stop" && e.FullyIdle || e.Event == agyTurnStarted
}

// agyCurrentConversations keeps, for each agy process, only the conversation
// it shows now. agy's /new, and a switch of project, start a new conversation
// in the same process and pane, and the old conversation's process still
// runs. The conversation with the latest hook is the one in the pane. The
// others are not open: a message typed into the pane would reach the new
// conversation, and their MCP tools could bind to the wrong one. replaced
// maps each dropped conversation to the one that took its process. infos is
// sorted by native ID, so a tie keeps the same choice on every pass.
//
// A subagent can hook from the process of a working conversation, so an older
// conversation that does not rest is dropped only when the newer one has
// rested for agyInterruptedSettle.
func agyCurrentConversations(infos []protocol.SessionInfo, events map[string]antigravityEvent, shown map[agyProc]agyShownConv, now time.Time) (current []protocol.SessionInfo, replaced map[string]string) {
	shows := map[agyProc]string{}
	listed := map[string]bool{}
	for _, info := range infos {
		listed[info.NativeID] = true
		e := events[info.NativeID]
		if cur, ok := shows[e.proc()]; !ok || e.Time.After(events[cur].Time) {
			shows[e.proc()] = info.NativeID
		}
	}
	// A conversation another process holds too is recorded at that process. The
	// first one still shows it, and what it showed before stays replaced.
	for p, c := range shown {
		if cur, ok := shows[p]; ok && listed[c.id] && c.at.After(events[cur].Time) {
			shows[p] = c.id
		}
	}
	replaced = map[string]string{}
	for _, info := range infos {
		e := events[info.NativeID]
		newest := shows[e.proc()]
		n := events[newest]
		rested := n.Time
		if n.Claimed.After(rested) {
			rested = n.Claimed
		}
		if newest != info.NativeID && (agyAtRest(e) || agyAtRest(n) && now.Sub(rested) >= agyInterruptedSettle) {
			replaced[info.NativeID] = newest
			continue
		}
		current = append(current, info)
	}
	return current, replaced
}

// agyMarkReplaces tells each conversation that took over a process which one
// it replaced, so the gateway registers it in that session's Agent and lead
// place and not in a default one. When several conversations held the pane
// before it, it follows the newest. infos are the current conversations.
func agyMarkReplaces(infos []protocol.SessionInfo, replaced map[string]string, events map[string]antigravityEvent) {
	for i := range infos {
		prev := ""
		for old, now := range replaced {
			if now == infos[i].NativeID && (prev == "" || events[old].Time.After(events[prev].Time)) {
				prev = old
			}
		}
		infos[i].Replaces = prev
	}
}

// endInterrupted puts each replaced conversation that never reported its end
// at rest, so the next turn of the new one does not open it again. A hook that
// arrived since events was read owns the newer state.
func (a *agyAdapter) endInterrupted(replaced map[string]string, events map[string]antigravityEvent) {
	a.d.mu.Lock()
	defer a.d.mu.Unlock()
	for old := range replaced {
		e := a.d.agyEvents[old]
		if agyAtRest(e) || !e.Time.Equal(events[old].Time) {
			continue
		}
		e.Event, e.FullyIdle = "Stop", true
		a.d.agyEvents[old], events[old] = e, e
	}
}

// noteReplaced records the gateway move of each conversation another one took
// the process of, and returns those still to be moved. A conversation that was
// itself moved away never takes another's work back, so two conversations
// cannot replace each other.
func (a *agyAdapter) noteReplaced(replaced map[string]string, events map[string]antigravityEvent) (unmoved []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for old := range a.moves {
		if _, ok := events[old]; !ok {
			delete(a.moves, old)
		}
	}
	for old, now := range replaced {
		mv := a.moves[old]
		if mv == nil {
			if a.moves[now] != nil {
				continue
			}
			mv = &agyMove{}
			a.moves[old] = mv
		}
		if !mv.done {
			mv.newNative = now
			unmoved = append(unmoved, old)
		}
	}
	return unmoved
}

// moveReplaced asks the gateway to mark each replaced conversation's session
// replaced by the new conversation's session. The gateway moves the lead
// role, the Agent, the workers and the waiting messages, and a later send to
// the old session goes to the new one with a note to the sender. It runs
// outside every lock, because it calls the gateway.
func (a *agyAdapter) moveReplaced() {
	type job struct{ old, newSID string }
	var jobs []job
	a.mu.Lock()
	for old, mv := range a.moves {
		if mv.done || mv.busy {
			continue
		}
		// The move may have been noted while the subagent passed for a main
		// conversation. A subagent runs inside a working conversation and
		// never takes its place.
		if a.subagents[mv.newNative] != nil {
			mv.done = true
			a.d.Logf("agy: conversation %s is a subagent; it does not replace conversation %s", mv.newNative, old)
			continue
		}
		if sid := a.d.SessionID("agy", mv.newNative); sid != "" {
			mv.busy = true
			jobs = append(jobs, job{old, sid})
		}
	}
	a.mu.Unlock()
	for _, j := range jobs {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		oldSID, moved, back, err := a.moveConversation(ctx, j.old, j.newSID)
		cancel()
		if err != nil {
			a.d.Logf("agy: cannot move replaced conversation %s to %s: %v", j.old, j.newSID, err)
		} else if moved {
			a.d.Logf("agy: a new conversation took the process of %s; session %s replaced it", oldSID, j.newSID)
		}
		a.mu.Lock()
		if mv := a.moves[j.old]; mv != nil {
			mv.busy, mv.tries = false, mv.tries+1
			mv.done = moved || back || mv.tries >= agyMoveTries
			if mv.done && !moved {
				a.d.Logf("agy: nothing moved from replaced conversation %s to %s", j.old, j.newSID)
			}
		}
		a.mu.Unlock()
	}
}

// moveConversation moves the work of the old conversation's session to newSID.
// The gateway is asked for that session, because a daemon that restarted since
// never registered it. back says newSID was itself replaced: moving to it
// would make two sessions point at each other.
func (a *agyAdapter) moveConversation(ctx context.Context, old, newSID string) (oldSID string, moved, back bool, err error) {
	raw, err := a.d.call(ctx, "query.agents", protocol.QueryAgents{Harness: "agy"})
	if err != nil {
		return "", false, false, err
	}
	var page protocol.AgentsResult
	if err := json.Unmarshal(raw, &page); err != nil {
		return "", false, false, err
	}
	for _, v := range page.Agents {
		if v.SessionID == newSID && v.ReplacedBy != "" {
			return "", false, true, nil
		}
		if v.NodeID == a.d.cfg.NodeID && v.NativeID == old {
			oldSID = v.SessionID
		}
	}
	if oldSID == "" || oldSID == newSID {
		return oldSID, false, false, nil
	}
	moved, err = a.d.moveSessionWork(ctx, oldSID, newSID)
	return oldSID, moved, false, err
}

// turnDue says whether a prompt agent-net took shows no hook after
// agyTurnConfirm: a typed message whose turn has not started, or a claimed
// turn that never reported. The caller holds a.mu.
func (a *agyAdapter) turnDue(id string, e antigravityEvent, now time.Time) bool {
	typed := a.typed[id]
	if e.Event != agyTurnStarted && len(typed) == 0 {
		return false
	}
	since := e.Time
	if e.Claimed.After(since) {
		since = e.Claimed
	}
	for _, q := range typed {
		if q.at.After(since) {
			since = q.at
		}
	}
	return now.Sub(since) >= agyTurnConfirm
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
			why := a.held[target.NativeID]
			a.mu.Unlock()
			return Result{Queued: true, Detail: cmp.Or(why, agyWaitingDetail)}
		}
	}
	// A message typed already, sent again by the gateway (after a daemon
	// restart, for one), waits for the hook of its turn. It is not typed twice.
	for i, q := range a.typed[target.NativeID] {
		if q.m.ID == m.ID {
			a.typed[target.NativeID][i].m, a.typed[target.NativeID][i].known = m, true
			a.mu.Unlock()
			return Result{Queued: true, Detail: agyTypedDetail}
		}
	}
	// Queue busy and unknown sessions atomically with their hooks.
	a.d.mu.Lock()
	event := a.d.agyEvents[target.NativeID]
	a.d.mu.Unlock()
	if event.Event != "Stop" {
		a.pending[target.NativeID] = append(a.pending[target.NativeID], m)
		a.mu.Unlock()
		// A busy session sends no hook when it goes idle if its Stop was lost,
		// so the message gets a read of its own.
		a.recheckLater(target.NativeID)
		return Result{Queued: true, Detail: agyWaitingDetail}
	}
	a.mu.Unlock()
	sent, uncertain, hold := a.typeInHerdr(peer, m)
	if sent || uncertain {
		if uncertain {
			return Result{Uncertain: true, Detail: "write failed after connecting; the message may have arrived"}
		}
		return Result{Queued: true, Detail: agyTypedDetail}
	}
	a.mu.Lock()
	if !slices.ContainsFunc(a.pending[target.NativeID], func(q protocol.Message) bool { return q.ID == m.ID }) {
		a.pending[target.NativeID] = append(a.pending[target.NativeID], m)
	}
	a.mu.Unlock()
	// The result carries the reason for this message; noteHold tells the others.
	a.noteHold(peer, hold, m.ID)
	return Result{Queued: true, Detail: cmp.Or(hold.why, agyWaitingDetail)}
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

// agentNetPane finds the pane of agent-net's herdr that runs the session, unless
// herdr shows that something else has the pane's foreground. A suspended agy
// leaves the pane to its shell, which would run typed text as commands.
// Typing is a write. The owner's own herdr is read-only (decision 0154), so a
// session there is not found and gets its messages from its next hook. The
// hold says why no pane was returned.
func (a *agyAdapter) agentNetPane(info protocol.SessionInfo) (agyHerdrPane, agyHold) {
	h, found := findHerdrPane(info.PID)
	if !found {
		h, found = findHerdrServer(info.PID)
	}
	bin := a.d.paneHerdr(h)
	if !found || bin == "" {
		return agyHerdrPane{}, agyHold{why: agyHoldNoPane}
	}
	panes, socket, err := a.d.herdrPanesFromServer(bin, h)
	if err != nil {
		return agyHerdrPane{}, agyHold{why: agyHoldHerdr, note: "herdr did not answer: " + err.Error()}
	}
	if !a.d.isAgentNetHerdr(bin, socket) {
		return agyHerdrPane{}, agyHold{why: agyHoldNoPane}
	}
	chain := pidChain(info.PID)
	blocked := ""
	for _, pane := range panes {
		if !herdrIDRe.MatchString(pane.PaneID) {
			continue
		}
		reported := pane.Session != nil && pane.Session.Agent == "agy" && pane.Session.Kind == "id" && pane.Session.Value == info.NativeID
		if !reported && !a.d.herdrHolds(bin, socket, pane.PaneID, chain) {
			continue
		}
		others, ok := a.d.herdrForeground(bin, socket, pane.PaneID, info.PID)
		if ok {
			return agyHerdrPane{bin: bin, socket: socket, pane: pane.PaneID}, agyHold{}
		}
		blocked = "pane " + pane.PaneID + ", which has " + others
	}
	if blocked != "" {
		return agyHerdrPane{}, agyHold{why: agyHoldBackground, note: "not in the foreground of " + blocked}
	}
	return agyHerdrPane{}, agyHold{why: agyHoldNoPane}
}

// noteHold records why typing into the session is held. A new reason is logged
// once and reported on the messages already waiting, except the one the caller
// reports itself.
func (a *agyAdapter) noteHold(info protocol.SessionInfo, hold agyHold, except string) {
	a.mu.Lock()
	changed := hold.why != "" && a.held[info.NativeID] != hold.why
	if changed {
		a.held[info.NativeID] = hold.why
	}
	a.mu.Unlock()
	// A hold that clears leaves no hook behind, so a message behind it gets a
	// read of its own. Every observation arms, not only a new reason: a message
	// that arrived while the reason stayed the same waits all the same.
	a.recheckLater(info.NativeID)
	if !changed {
		return
	}
	var waiting []string
	a.mu.Lock()
	for _, q := range a.pending[info.NativeID] {
		if q.ID != except {
			waiting = append(waiting, q.ID)
		}
	}
	a.mu.Unlock()
	a.d.Logf("agy: not typing into session %s (conversation %s, agy pid %d): %s",
		a.d.SessionID("agy", info.NativeID), info.NativeID, info.PID, cmp.Or(hold.note, strings.TrimPrefix(hold.why, "waiting: ")))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, id := range waiting {
		a.d.sendUpdate(ctx, id, protocol.StateDispatched, a.d.withFileRoute(id, hold.why))
	}
}

// recheckLater schedules the next pane read of a conversation whose messages
// wait, unless one is already scheduled. The read slows down while the wait
// lasts, so a draft left in place costs a read a minute, not a loop.
func (a *agyAdapter) recheckLater(conv string) {
	a.mu.Lock()
	if !a.recheckAble(conv) {
		a.mu.Unlock()
		return
	}
	r := a.rechecks[conv]
	if r == nil {
		r = &agyRecheck{}
		a.rechecks[conv] = r
	}
	if r.waiting {
		a.mu.Unlock()
		return
	}
	if r.wait == 0 {
		r.wait = agyRecheckFirst
	} else {
		r.wait = min(2*r.wait, agyRecheckMax)
	}
	r.waiting = true
	r.gen++
	gen, wait := r.gen, r.wait
	a.mu.Unlock()
	a.afterRecheck(conv, gen, wait)
}

// afterRecheck runs recheckHeld once wait passes, or not at all when the
// daemon stops first. goBackground makes Stop wait for the read, so no read
// races the closed database.
func (a *agyAdapter) afterRecheck(conv string, gen int64, wait time.Duration) {
	done := a.ctx
	if done == nil {
		done = context.Background()
	}
	a.d.goBackground(func() {
		t := time.NewTimer(wait)
		defer t.Stop()
		select {
		case <-t.C:
		case <-done.Done():
			return
		}
		a.recheckHeld(conv, gen)
	})
}

// recheckAble says whether a conversation's messages still wait for a read: it
// has one that has not expired, and the wait is one a read can end. Messages
// with control characters never become typeable, so they get no read. The
// caller holds a.mu.
func (a *agyAdapter) recheckAble(conv string) bool {
	if a.held[conv] == agyHoldControlChars {
		return false
	}
	now := time.Now()
	for _, q := range a.pending[conv] {
		if q.ExpiresAt.IsZero() || now.Before(q.ExpiresAt) {
			return true
		}
	}
	return false
}

// recheckHeld reads a waiting session's pane again and types its message once
// the screen lets it in. Nothing reports a draft the owner clears, a screen
// that stops working or a herdr that answers again, so this read is the only
// thing that ends those waits. It keeps waiting while the hold lasts, and it
// stops when nothing waits any more.
func (a *agyAdapter) recheckHeld(conv string, gen int64) {
	a.mu.Lock()
	r := a.rechecks[conv]
	if r == nil || r.gen != gen {
		a.mu.Unlock()
		return
	}
	r.waiting = false
	peer, known := a.peers[conv]
	able := a.recheckAble(conv)
	a.mu.Unlock()
	if !able || !known {
		// Nothing to type, or no session to type into: the next delivery or
		// discovery pass starts the reads again.
		a.dropRecheck(conv, gen)
		return
	}
	// A turn agent-net took is checkTurn's: it confirms the turn, finds the
	// typed text there and gives the turn back when it was lost. This read has
	// nothing to decide, so it stops.
	a.d.mu.Lock()
	event := a.d.agyEvents[conv]
	a.d.mu.Unlock()
	if event.Event == agyTurnStarted {
		a.dropRecheck(conv, gen)
		return
	}
	a.typeQueued(peer, true)
	a.mu.Lock()
	able = a.recheckAble(conv)
	a.mu.Unlock()
	if able {
		a.recheckLater(conv)
		return
	}
	a.dropRecheck(conv, gen)
}

// dropRecheck forgets the scheduled read of conv when gen still names it.
func (a *agyAdapter) dropRecheck(conv string, gen int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if r := a.rechecks[conv]; r != nil && r.gen == gen && !r.waiting {
		delete(a.rechecks, conv)
	}
}

// agyTurnStarted is a session whose idle prompt agent-net typed into. It is a
// state of its own, not a hook: it keeps a second message from using the same
// turn, and it is saved like a hook so a daemon restart does not type again
// before the turn reports PreInvocation.
const agyTurnStarted = "TurnStarted"

func (a *agyAdapter) typeInHerdr(info protocol.SessionInfo, m protocol.Message) (sent, uncertain bool, hold agyHold) {
	text := codexFrame(m)
	if !herdrTypeable(text) {
		return false, false, agyHold{why: agyHoldControlChars}
	}
	pane, hold := a.agentNetPane(info)
	if hold.why != "" {
		return false, false, hold
	}
	return a.typeInPane(info, pane, text, &m, false)
}

// typeInPane reads the idle session's screen, takes its turn, then types text
// and Enter. The text starts a turn, so the session stops being idle at once: a
// second message waits for that turn's hook instead of being typed while agy
// reads the first. m, when set, is the message the text frames: it is recorded
// as typed until that turn's hook confirms it. Nothing is claimed or woken for
// a screen that holds the text back: the next discovery pass reads it again. A
// hold with no reason means a turn started meanwhile.
//
// recheck says this is the scheduled read of a waiting session. A Stop hook can
// be lost, and then no pass looks at the session again; on a recheck the screen
// is the proof instead, and a session left busy that shows an idle prompt with
// no draft can take a turn.
func (a *agyAdapter) typeInPane(info protocol.SessionInfo, pane agyHerdrPane, text string, m *protocol.Message, recheck bool) (sent, uncertain bool, hold agyHold) {
	start := agyProcessStart(info.PID)
	a.d.mu.Lock()
	seen := a.d.agyEvents[info.NativeID]
	a.d.mu.Unlock()
	if seen.Event != "Stop" && !recheck {
		return false, false, agyHold{}
	}
	if seen.PID != info.PID || start == "" || start != seen.ProcessStart {
		return false, false, agyHold{why: agyHoldProcess}
	}
	// The owner's draft in the input box is never typed over. A Stop with
	// fullyIdle false leaves background work running, so then only the screen can
	// prove the main prompt itself is idle.
	screen, err := a.d.herdrVisibleScreen(pane.bin, pane.socket, pane.pane)
	if err != nil {
		return false, false, agyHold{why: agyHoldScreen, note: "cannot read the pane's screen: " + err.Error()}
	}
	if why := agyScreenHold(screen, !seen.FullyIdle || seen.Event != "Stop"); why != "" {
		return false, false, agyHold{why: why}
	}
	// Take the turn that screen showed, not one that came after it.
	a.d.mu.Lock()
	event := a.d.agyEvents[info.NativeID]
	takeable := event.Event == "Stop" || recheck && event.Event != agyTurnStarted
	idle := takeable && event.PID == info.PID && event.ProcessStart == start && event.Time.Equal(seen.Time)
	lostStop := idle && event.Event != "Stop"
	if idle {
		event.Event, event.Claimed = agyTurnStarted, a.now()
		a.d.agyEvents[info.NativeID] = event
	}
	a.d.mu.Unlock()
	if !idle {
		return false, false, agyHold{}
	}
	if lostStop {
		// The session looked busy, so no discovery pass read it again.
		a.d.Logf("agy: the Stop hook of session %s (conversation %s) never came; the screen shows agy idle, so its waiting message is typed",
			a.d.SessionID("agy", info.NativeID), info.NativeID)
	}
	a.mu.Lock()
	delete(a.held, info.NativeID)
	a.mu.Unlock()
	// The text is agent-net's, not the owner's: the hook that follows may
	// report it as the last user input.
	a.owner.noteAgentText(info.NativeID, text)
	// The session is no longer idle; show and save that.
	defer a.wake()
	// Record the message before typing: the hook of its turn can come before
	// send-keys returns.
	if m != nil {
		a.noteTyped(info.NativeID, *m)
	}
	if _, err := a.d.herdrRun(pane.bin, pane.socket, "pane", "send-text", pane.pane, agyPasted(text)); err != nil {
		a.forgetTyped(info.NativeID, m)
		return false, true, agyHold{}
	}
	if _, err := a.d.herdrRun(pane.bin, pane.socket, "pane", "send-keys", pane.pane, "enter"); err != nil {
		a.forgetTyped(info.NativeID, m)
		return false, true, agyHold{}
	}
	return true, false, agyHold{}
}

// loadTyped brings back the typed messages an earlier daemon was waiting to
// see confirmed. A row of a conversation the daemon no longer holds is gone
// with its process.
func (a *agyAdapter) loadTyped() {
	if a.d.st == nil {
		return
	}
	rows, err := a.d.st.agyTyped()
	if err != nil {
		a.d.Logf("agy: cannot read typed messages: %v", err)
		return
	}
	a.d.mu.Lock()
	events := a.d.agyEvents
	keep := map[string]bool{}
	for _, r := range rows {
		_, keep[r.MessageID] = events[r.ConversationID]
	}
	a.d.mu.Unlock()
	for _, r := range rows {
		if !keep[r.MessageID] {
			if err := a.d.st.dropAgyTyped(r.MessageID); err != nil {
				a.d.Logf("agy: cannot forget typed message %s: %v", r.MessageID, err)
			}
			continue
		}
		a.typed[r.ConversationID] = append(a.typed[r.ConversationID], agyTypedMsg{m: protocol.Message{ID: r.MessageID}, at: r.At})
	}
}

// noteTyped records m as typed into the conversation's pane, in memory and in
// the state database.
func (a *agyAdapter) noteTyped(conv string, m protocol.Message) {
	now := a.now()
	if err := a.d.st.saveAgyTyped(agyTypedRow{MessageID: m.ID, ConversationID: conv, At: now}); err != nil {
		a.d.Logf("agy: cannot save typed message %s: %v", m.ID, err)
	}
	a.mu.Lock()
	a.typed[conv] = append(a.typed[conv], agyTypedMsg{m: m, known: true, at: now})
	a.mu.Unlock()
}

// forgetTyped removes m, when set, from the typed messages of conv.
func (a *agyAdapter) forgetTyped(conv string, m *protocol.Message) {
	if m == nil {
		return
	}
	a.mu.Lock()
	kept := a.typed[conv][:0]
	for _, q := range a.typed[conv] {
		if q.m.ID != m.ID {
			kept = append(kept, q)
		}
	}
	if len(kept) == 0 {
		delete(a.typed, conv)
	} else {
		a.typed[conv] = kept
	}
	a.mu.Unlock()
	if err := a.d.st.dropAgyTyped(m.ID); err != nil {
		a.d.Logf("agy: cannot forget typed message %s: %v", m.ID, err)
	}
}

// checkTurn reads the pane of a session whose typed turn shows no hook after
// agyTurnConfirm. agy can take the text and miss the Enter, or get the text
// while it still finishes its last turn; then no turn starts and no hook
// comes. Without this check the session looked busy until the owner typed.
//
//   - The typed text still in the input box: only the Enter was lost. Press
//     it again.
//   - An empty, idle prompt: the text was lost. The session is idle again, its
//     typed messages wait at the head of its queue, and the first is typed.
//   - Anything else (a turn running, the owner's draft, an unreadable
//     screen): wait for the next pass.
//
// A session that agentNetPane does not find, because it is in no pane of
// agent-net's herdr or not in the foreground there, cannot be typed into. Its
// claim is given back so it shows idle. Its messages wait for its hooks, or
// are typed once it is in the foreground again, so text a shell took instead
// of agy is not lost.
func (a *agyAdapter) checkTurn(info protocol.SessionInfo) {
	a.checkMu.Lock()
	defer a.checkMu.Unlock()
	a.d.mu.Lock()
	event := a.d.agyEvents[info.NativeID]
	a.d.mu.Unlock()
	a.mu.Lock()
	due := a.turnDue(info.NativeID, event, a.now())
	a.mu.Unlock()
	if !due {
		return
	}
	start := agyProcessStart(info.PID)
	pane, hold := a.agentNetPane(info)
	ok := hold.why == ""
	if ok {
		screen, err := a.d.herdrVisibleScreen(pane.bin, pane.socket, pane.pane)
		if err != nil {
			return
		}
		if agyTypedInBox(screen, a.typedTexts(info.NativeID)) {
			if _, err := a.d.herdrRun(pane.bin, pane.socket, "pane", "send-keys", pane.pane, "enter"); err == nil {
				a.reclaim(info.NativeID)
			}
			return
		}
		if !agyPromptIdle(screen) {
			return
		}
	}
	a.giveBackTurn(info, start)
	if ok {
		a.typeQueued(info, false)
	} else {
		// After the messages are back, so each of them shows the reason.
		a.noteHold(info, hold, "")
	}
}

// typedTexts are the frames of the typed messages of conv that the daemon
// holds whole.
func (a *agyAdapter) typedTexts(conv string) []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, q := range a.typed[conv] {
		if q.known {
			out = append(out, codexFrame(q.m))
		}
	}
	return out
}

// reclaim starts the wait for the turn's hook again after another Enter.
func (a *agyAdapter) reclaim(conv string) {
	now := a.now()
	a.d.mu.Lock()
	defer a.d.mu.Unlock()
	if e, ok := a.d.agyEvents[conv]; ok {
		e.Claimed = now
		a.d.agyEvents[conv] = e
	}
}

// giveBackTurn makes a session whose claimed turn never started idle again.
// Its typed messages go back to the head of its queue, in order, so they are
// typed again; one known only by its ID comes back when the gateway sends it.
func (a *agyAdapter) giveBackTurn(info protocol.SessionInfo, start string) {
	a.restoreIdle(info, start)
	a.mu.Lock()
	typed := a.typed[info.NativeID]
	delete(a.typed, info.NativeID)
	var back []protocol.Message
	for _, q := range typed {
		if q.known {
			back = append(back, q.m)
		}
	}
	if len(back) > 0 {
		a.pending[info.NativeID] = append(back, a.pending[info.NativeID]...)
	}
	a.mu.Unlock()
	for _, q := range typed {
		if err := a.d.st.dropAgyTyped(q.m.ID); err != nil {
			a.d.Logf("agy: cannot forget typed message %s: %v", q.m.ID, err)
		}
	}
}

// restoreIdle puts back the Stop of a claimed turn that never started. A hook
// that arrived in between owns the newer state, so only the same claim is
// restored.
func (a *agyAdapter) restoreIdle(info protocol.SessionInfo, start string) {
	a.d.mu.Lock()
	event := a.d.agyEvents[info.NativeID]
	restore := event.Event == agyTurnStarted && event.PID == info.PID && event.ProcessStart == start
	if restore {
		event.Event = "Stop"
		a.d.agyEvents[info.NativeID] = event
	}
	a.d.mu.Unlock()
	if restore {
		a.wake()
	}
}

// agyPasteStart and agyPasteEnd bracket one paste. agy takes the text between
// them as a single input event, so a long message does not make it redraw for
// every character.
const (
	agyPasteStart = "\x1b[200~"
	agyPasteEnd   = "\x1b[201~"
)

// agyPasted brackets text as one paste.
func agyPasted(text string) string { return agyPasteStart + text + agyPasteEnd }

// agyScreenLines splits a screen read as ANSI into its rows.
func agyScreenLines(screen string) []string {
	return strings.Split(strings.ReplaceAll(screen, "\r\n", "\n"), "\n")
}

// agyInputBox finds agy's input box and returns its top and bottom rule rows.
// The box is the lowest pair of horizontal rules whose first row between them
// starts with the prompt ">". agy draws a subagent panel and the footer below
// the box, so the box is not always the last two rules on the screen.
func agyInputBox(lines []string) (int, int, bool) {
	var rules []int
	for i, line := range lines {
		if text, _ := agyStyledRunes(line); agyIsRule(text) {
			rules = append(rules, i)
		}
	}
	for k := len(rules) - 2; k >= 0; k-- {
		top, bottom := rules[k], rules[k+1]
		if text, _ := agyStyledRunes(lines[top+1]); len(text) > 0 && text[0] == '>' {
			return top, bottom, true
		}
	}
	return 0, 0, false
}

// agyInputHasDraft says whether the owner has text in agy's input box. Text in
// the normal colour is the owner's draft; dim text is a hint. A screen without
// a box has no draft to protect.
func agyInputHasDraft(screen string) bool {
	lines := agyScreenLines(screen)
	top, bottom, ok := agyInputBox(lines)
	return ok && agyBoxHasDraft(lines, top, bottom)
}

// agyBoxHasDraft reads the rows inside the box at top and bottom.
func agyBoxHasDraft(lines []string, top, bottom int) bool {
	// agy leaves startup log lines on the box's row until its next repaint,
	// but the hint below the box says the input is empty.
	for row := bottom + 1; row < len(lines); row++ {
		if text, _ := agyStyledRunes(lines[row]); strings.Contains(string(text), "? for shortcuts") {
			return false
		}
	}
	for row := top + 1; row < bottom; row++ {
		text, dim := agyStyledRunes(lines[row])
		if row == top+1 && len(text) > 0 && text[0] == '>' {
			text, dim = text[1:], dim[1:]
		}
		for i, r := range text {
			if r != ' ' && r != '\t' && !dim[i] {
				return true
			}
		}
	}
	return false
}

// agyTypedInBox says whether text agent-net typed still sits in agy's input
// box: the box holds agy's chip for a paste, or begins with the first words of
// one of texts. The owner's own draft matches neither.
func agyTypedInBox(screen string, texts []string) bool {
	lines := agyScreenLines(screen)
	top, bottom, ok := agyInputBox(lines)
	if !ok || !agyBoxHasDraft(lines, top, bottom) {
		return false
	}
	box := agyBoxText(lines, top, bottom)
	if strings.HasPrefix(box, "[Pasted text") {
		return true
	}
	for _, t := range texts {
		first, _, _ := strings.Cut(strings.TrimSpace(t), "\n")
		if r := []rune(strings.TrimSpace(first)); len(r) > 0 && strings.HasPrefix(box, string(r[:min(len(r), 24)])) {
			return true
		}
	}
	return false
}

// agyBoxText is the text in the normal colour inside the box at top and
// bottom, rows joined with a space, without the prompt.
func agyBoxText(lines []string, top, bottom int) string {
	var rows []string
	for row := top + 1; row < bottom; row++ {
		text, dim := agyStyledRunes(lines[row])
		if row == top+1 && len(text) > 0 && text[0] == '>' {
			text, dim = text[1:], dim[1:]
		}
		var b strings.Builder
		for i, r := range text {
			if !dim[i] {
				b.WriteRune(r)
			}
		}
		if row := strings.TrimSpace(b.String()); row != "" {
			rows = append(rows, row)
		}
	}
	return strings.Join(rows, " ")
}

// agyWorkingMarkers are the footer hints agy draws while its main loop works.
var agyWorkingMarkers = []string{"esc to interrupt", "esc to cancel", "ctrl+c to stop"}

// agyScreenHold says why the screen does not let agent-net type, or "". While
// background work runs, the screen also has to show an idle main prompt.
func agyScreenHold(screen string, background bool) string {
	switch {
	case agyInputHasDraft(screen):
		return agyHoldDraft
	case !background || agyPromptIdle(screen):
		return ""
	}
	if _, _, ok := agyInputBox(agyScreenLines(screen)); !ok {
		return agyHoldNoBox
	}
	return agyHoldWorking
}

// agyPromptIdle says whether agy's main prompt is empty and waiting. It needs
// a readable input box with no draft, and no working sign: a working hint in
// the footer or a spinner row above the box. Hints are read below the box only,
// because the transcript above can name them and stays on an idle screen. The
// idle hint "? for shortcuts" is not needed, because agy blanks the footer's
// left side under a subagent panel. A Stop with fullyIdle false leaves background work running, so this
// screen is the only proof that the main loop itself can take a turn.
func agyPromptIdle(screen string) bool {
	lines := agyScreenLines(screen)
	top, bottom, ok := agyInputBox(lines)
	if !ok || agyBoxHasDraft(lines, top, bottom) {
		return false
	}
	for _, line := range lines[bottom+1:] {
		text, _ := agyStyledRunes(line)
		for _, marker := range agyWorkingMarkers {
			if strings.Contains(string(text), marker) {
				return false
			}
		}
	}
	return !agySpinnerAbove(lines, top)
}

// agySpinnerAbove says whether a spinner row sits just above the box's top
// rule. agy draws a row such as "⣟  Generating..." with a tip row below it, so
// the three rows above the rule are checked.
func agySpinnerAbove(lines []string, top int) bool {
	for row := max(0, top-3); row < top; row++ {
		if text, _ := agyStyledRunes(lines[row]); agyStartsWithSpinner(text) {
			return true
		}
	}
	return false
}

// agyStartsWithSpinner says whether the first visible character of a row is a
// braille pattern, which agy uses for its spinner.
func agyStartsWithSpinner(text []rune) bool {
	for _, r := range text {
		if r == ' ' || r == '\t' {
			continue
		}
		return r >= 0x2800 && r <= 0x28FF
	}
	return false
}

// agyIsRule says whether a screen row is one of the horizontal rules that
// frame agy's input box.
func agyIsRule(text []rune) bool {
	n := 0
	for _, r := range text {
		switch r {
		case ' ', '\t':
		case '─':
			n++
		default:
			return false
		}
	}
	return n >= 8
}

// agyStyledRunes returns a screen row without its control sequences and, per
// rune, whether agy drew it dim. agy draws hints with the dim attribute or
// colour 8, and the owner's text in the normal colour.
func agyStyledRunes(line string) ([]rune, []bool) {
	var text []rune
	var dim []bool
	on := false
	for i := 0; i < len(line); {
		if line[i] == 0x1b && i+1 < len(line) {
			switch line[i+1] {
			case '[':
				j := i + 2
				for j < len(line) && (line[j] < 0x40 || line[j] > 0x7e) {
					j++
				}
				if j < len(line) {
					if line[j] == 'm' {
						on = agySGRDim(line[i+2:j], on)
					}
					j++
				}
				i = j
				continue
			case ']':
				j := i + 2
				for j < len(line) {
					if line[j] == 0x07 {
						j++
						break
					}
					if line[j] == 0x1b && j+1 < len(line) && line[j+1] == '\\' {
						j += 2
						break
					}
					j++
				}
				i = j
				continue
			}
		}
		r, size := utf8.DecodeRuneInString(line[i:])
		if r == '\r' {
			i += size
			continue
		}
		text = append(text, r)
		dim = append(dim, on)
		i += size
	}
	return text, dim
}

// agySGRDim applies one SGR sequence to the dim state. Only the values agy
// writes for hints matter.
func agySGRDim(params string, on bool) bool {
	if params == "" {
		return false
	}
	codes := strings.Split(params, ";")
	for i := 0; i < len(codes); i++ {
		n, _ := strconv.Atoi(codes[i])
		switch n {
		case 0:
			on = false
		case 2:
			on = true
		case 22, 39, 49:
			on = false
		case 90:
			on = true
		case 38, 48:
			if i+2 < len(codes) && codes[i+1] == "5" {
				v, _ := strconv.Atoi(codes[i+2])
				on = n == 38 && v == 8
				i += 2
			} else if i+4 < len(codes) && codes[i+1] == "2" {
				on = false
				i += 4
			}
		}
	}
	return on
}

// typeQueued types the first waiting message of an idle session into its pane
// of agent-net's herdr. A message waits there when it came while the session
// was busy or unknown and no hook took it, as for a resumed agy, which sends
// no hook until its first prompt. The other messages go with the hooks of the
// turn it starts. recheck says the caller is the scheduled read of a waiting
// session: then a session its hooks left busy is taken as idle when the screen
// proves it, because the Stop that would have said so never came. It returns
// whether a message was typed, and why not when one was held.
func (a *agyAdapter) typeQueued(peer protocol.SessionInfo, recheck bool) (typed bool, hold agyHold) {
	// A pass that finds typing in progress returns instead of waiting. The pass
	// that holds typeMu owns the queue head until its claim, and the next pass (a
	// kick, a recheck or the ticker) retries anything this one leaves.
	if !a.typeMu.TryLock() {
		return false, agyHold{}
	}
	defer a.typeMu.Unlock()
	// A message leaves the queue only for a session that can take it. typeInPane
	// makes the same check, but only after the message is off the queue, where a
	// hook could miss it.
	a.d.mu.Lock()
	event := a.d.agyEvents[peer.NativeID]
	a.d.mu.Unlock()
	if event.Event != "Stop" && (!recheck || event.Event == agyTurnStarted) {
		return false, agyHold{}
	}
	var m protocol.Message
	var text string
	found, blocked := false, false
	a.mu.Lock()
	for _, q := range a.pending[peer.NativeID] {
		if !q.ExpiresAt.IsZero() && !time.Now().Before(q.ExpiresAt) {
			continue
		}
		// One that cannot be typed goes with the hook of a later one.
		if frame := codexFrame(q); herdrTypeable(frame) {
			m, text, found = q, frame, true
			break
		}
		blocked = true
	}
	a.mu.Unlock()
	if !found {
		if blocked {
			return false, agyHold{why: agyHoldControlChars}
		}
		return false, agyHold{}
	}
	pane, hold := a.agentNetPane(peer)
	if hold.why != "" {
		return false, hold
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// A delivery in progress owns the message, and it stays queued.
	if a.delivering(m.ID) {
		return false, agyHold{}
	}
	if !a.d.startDelivery(ctx, m) {
		// startDelivery reported an earlier result of the message. Another
		// delivery that began in between still owns it.
		if !a.delivering(m.ID) {
			a.unqueue(peer.NativeID, m.ID)
		}
		return false, agyHold{}
	}
	defer a.d.releaseDelivery(m.ID)
	if !a.unqueue(peer.NativeID, m.ID) {
		// A hook dropped it as expired meanwhile.
		if err := a.d.st.clearDelivery(m.ID); err != nil {
			a.d.Logf("agy: cannot clear delivery %s: %v", m.ID, err)
		}
		return false, agyHold{}
	}
	sent, uncertain, hold := a.typeInPane(peer, pane, text, &m, recheck)
	switch {
	case uncertain:
		a.d.finishDelivery(ctx, m, Result{Uncertain: true, Detail: "write failed after connecting; the message may have arrived"})
		return false, agyHold{}
	case sent:
		a.d.finishDelivery(ctx, m, Result{Queued: true, Detail: agyTypedDetail})
		return true, agyHold{}
	default:
		// Held, or the session began a turn since the refresh.
		a.mu.Lock()
		a.pending[peer.NativeID] = append([]protocol.Message{m}, a.pending[peer.NativeID]...)
		a.mu.Unlock()
		if err := a.d.st.clearDelivery(m.ID); err != nil {
			a.d.Logf("agy: cannot clear delivery %s: %v", m.ID, err)
		}
		return false, hold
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
// plan is the session's charter send, which a PreInvocation of an owned session
// carries (see withCharterStep).
func (a *agyAdapter) takeHook(e antigravityEvent, pid int, plan charterPlan) *agyHookReply {
	if e.Event != "Stop" && e.Event != "PreInvocation" {
		return &agyHookReply{value: map[string]any{}}
	}
	// The recorded process, not the last pass's: the owner may have just gone
	// to another process that holds the conversation.
	a.d.mu.Lock()
	recorded := a.d.agyEvents[e.ConversationID].PID
	a.d.mu.Unlock()
	_, ok := a.peers[e.ConversationID]
	if !ok || !pidChain(pid)[recorded] || a.d.agyWorkerConversation(e.ConversationID) {
		return &agyHookReply{value: map[string]any{}}
	}
	// A PreInvocation is the turn a typed message started: agy took the text.
	var typed []string
	if e.Event == "PreInvocation" {
		for _, q := range a.typed[e.ConversationID] {
			typed = append(typed, q.m.ID)
		}
		delete(a.typed, e.ConversationID)
	}
	reply := a.takePending(e)
	reply.daemon, reply.typed = a.d, typed
	if plan.text != "" && e.Event == "PreInvocation" {
		reply = withCharterStep(reply, plan, a.d)
	}
	return reply
}

// takePending hands the session's waiting messages to the hook. The caller
// holds a.mu.
func (a *agyAdapter) takePending(e antigravityEvent) *agyHookReply {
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
		delete(a.held, e.ConversationID)
	} else {
		a.pending[e.ConversationID] = remaining
	}

	if len(frames) == 0 {
		return &agyHookReply{value: map[string]any{}}
	}
	for _, f := range frames {
		a.owner.noteAgentText(e.ConversationID, f)
	}
	text := strings.Join(frames, "\n\n")
	if e.Event == "Stop" {
		// The continuation immediately starts another turn; do not type an
		// idle message into its pane during the gap before PreInvocation.
		a.d.mu.Lock()
		current := a.d.agyEvents[e.ConversationID]
		current.Event, current.Claimed = agyTurnStarted, a.now()
		a.d.agyEvents[e.ConversationID] = current
		a.d.mu.Unlock()
		return &agyHookReply{value: map[string]any{"decision": "continue", "reason": text}, daemon: a.d, messages: delivered}
	}
	return &agyHookReply{value: map[string]any{"injectSteps": []map[string]string{{"userMessage": text}}}, daemon: a.d, messages: delivered}
}

func (a *agyAdapter) events() map[string]antigravityEvent {
	a.d.mu.Lock()
	defer a.d.mu.Unlock()
	out := make(map[string]antigravityEvent, len(a.d.agyEvents))
	for id, e := range a.d.agyEvents {
		out[id] = e
	}
	return out
}

// agyProc is one agy process.
type agyProc struct {
	pid   int
	start string
}

func (p agyProc) live() bool { return agyMainLive(p.pid, p.start) }

func (e antigravityEvent) proc() agyProc { return agyProc{e.PID, e.ProcessStart} }

// agyShownConv is the conversation a process had its latest hook on.
type agyShownConv struct {
	id string
	at time.Time
}

// noteAgyHolder records that the process had a hook of the conversation.
func (d *Daemon) noteAgyHolder(conversation string, p agyProc, at time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.agyHolders == nil {
		d.agyHolders = map[string]map[agyProc]time.Time{}
	}
	if d.agyHolders[conversation] == nil {
		d.agyHolders[conversation] = map[agyProc]time.Time{}
	}
	if old, ok := d.agyHolders[conversation][p]; !ok || at.After(old) {
		d.agyHolders[conversation][p] = at
	}
}

// agyShownLocked is what each process shows by its latest hook. A subagent
// runs inside a conversation and is never what a process shows. The caller
// holds d.mu.
func (d *Daemon) agyShownLocked(summaries map[string]agySummary) map[agyProc]agyShownConv {
	shown := map[agyProc]agyShownConv{}
	note := func(p agyProc, id string, at time.Time) {
		if cur, ok := shown[p]; !summaries[id].subagent() && (!ok || at.After(cur.at) || at.Equal(cur.at) && id < cur.id) {
			shown[p] = agyShownConv{id, at}
		}
	}
	for id, e := range d.agyEvents {
		if e.Started {
			note(e.proc(), id, e.Time)
		}
	}
	for id, holders := range d.agyHolders {
		for p, at := range holders {
			note(p, id, at)
		}
	}
	return shown
}

func (d *Daemon) agyShown(summaries map[string]agySummary) map[agyProc]agyShownConv {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.agyShownLocked(summaries)
}

func (a *agyAdapter) pruneHolders() {
	a.d.mu.Lock()
	all := map[agyProc]bool{}
	for _, holders := range a.d.agyHolders {
		for p := range holders {
			all[p] = false
		}
	}
	a.d.mu.Unlock()
	for p := range all {
		all[p] = p.live()
	}
	a.d.mu.Lock()
	defer a.d.mu.Unlock()
	for id, holders := range a.d.agyHolders {
		for p := range holders {
			if live, checked := all[p]; checked && !live {
				delete(holders, p)
			}
		}
		if len(holders) == 0 {
			delete(a.d.agyHolders, id)
		}
	}
}

// failOver moves a conversation whose recorded process ended to another live
// process that already sent a hook for it.
func (a *agyAdapter) failOver(summaries map[string]agySummary) {
	for id, e := range a.events() {
		if !e.Started || e.proc().live() {
			continue
		}
		a.d.mu.Lock()
		shown := a.d.agyShownLocked(summaries)
		var next agyProc
		var at time.Time
		for p, t := range a.d.agyHolders[id] {
			if p != e.proc() && shown[p].id == id && (next.pid == 0 || t.After(at)) {
				next, at = p, t
			}
		}
		// A hook that came meanwhile knows better.
		if cur := a.d.agyEvents[id]; next.pid != 0 && cur.proc() == e.proc() {
			cur.PID, cur.ProcessStart, cur.Event, cur.FullyIdle = next.pid, next.start, "Stop", false
			a.d.agyEvents[id] = cur
		}
		a.d.mu.Unlock()
	}
}

// warnHolders tells the owner that two processes hold one conversation, so
// that one can be closed.
func (a *agyAdapter) warnHolders(id string, pid int, shown map[agyProc]agyShownConv) string {
	a.d.mu.Lock()
	pids := []int{pid}
	for p := range a.d.agyHolders[id] {
		if p.pid != pid && shown[p].id == id {
			pids = append(pids, p.pid)
		}
	}
	a.d.mu.Unlock()
	if len(pids) == 1 {
		return ""
	}
	slices.Sort(pids)
	list := make([]string, len(pids))
	for i, p := range pids {
		list[i] = strconv.Itoa(p)
	}
	rest := "the other one"
	if len(pids) > 2 {
		rest = "the others"
	}
	return fmt.Sprintf("%d agy processes hold this conversation (pid %s and %s). Messages go to pid %d. Close %s.",
		len(pids), strings.Join(list[:len(list)-1], ", "), list[len(list)-1], pid, rest)
}

// agyHeadless says whether an agy command line runs one prompt and ends, as a
// worker's does. It holds no pane to type into.
func agyHeadless(args []string) bool {
	for i := 1; i < len(args); i++ {
		flag, _, _ := strings.Cut(args[i], "=")
		switch flag {
		case "-p", "--print", "--prompt":
			return true
		case "-i", "--prompt-interactive":
			i++
		}
	}
	return false
}

// agyTakesOver says whether a hook comes from another agy process that runs
// the conversation: the owner opened it twice, and the latest hook says which
// one is in use.
func (d *Daemon) agyTakesOver(e antigravityEvent, pid int, paths []string) bool {
	if len(e.WorkspacePaths) > 0 {
		paths = e.WorkspacePaths
	}
	root := agyAncestor(pid)
	return root != 0 && !agyHeadless(processArgs(root)) && !agyRefusesFolder(root, paths) &&
		d.workerForPeer(root) == nil && !d.agyWorkerConversation(e.ConversationID)
}

func (lc *localConn) helloInteractiveAgy(p helloParams, pid int) (any, error) {
	d := lc.d
	if p.StartRef != "" {
		d.noteAgyMCPStart(p.StartRef, p.NativeID, p.Cwd, pid)
	}
	lc.mu.Lock()
	lc.client, lc.peerPID, lc.agyNativeID = "mcp", pid, p.NativeID
	lc.mu.Unlock()
	if lc.bindInteractiveAgy() {
		lc.mu.Lock()
		ls := lc.ls
		lc.mu.Unlock()
		return d.mcpHelloResult(ls, "agy", p.Version), nil
	}
	res := map[string]any{"node_id": d.cfg.NodeID, "version": d.helloVersion()}
	d.helloAnnounced(res, "agy", p.NativeID)
	return res, nil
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
