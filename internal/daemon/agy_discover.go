package daemon

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// agy sends a hook only when it takes a turn, so a main that waits, on a
// subagent for one, says nothing after the daemon lost its record. This file
// finds such a process again from what is certain, and keeps track of two
// processes that hold one conversation.

// agyProcesses lists the processes discovery looks at for an agy that sends no
// hook. Tests set it before any daemon starts.
var agyProcesses atomic.Pointer[func() []int]

// These readers let recovery filter process names before reading command lines.
var agyProcessName = osProcessName
var agyProcessArgs = osProcessArgs

func init() {
	list := osProcessList
	agyProcesses.Store(&list)
}

// agyStartsSchema keeps which conversation each agent-net start shows. The
// command line of a started agy names only its start.
const agyStartsSchema = `CREATE TABLE IF NOT EXISTS agy_starts (
	start_ref TEXT PRIMARY KEY, conversation_id TEXT NOT NULL, pid INTEGER NOT NULL, process_start TEXT NOT NULL)`

// agyStart is what a start's process shows.
type agyStart struct {
	conversation string
	proc         agyProc
}

func (s *state) agyStarts() (map[string]agyStart, error) {
	rows, err := s.db.Query(`SELECT start_ref,conversation_id,pid,process_start FROM agy_starts`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]agyStart{}
	for rows.Next() {
		var ref string
		var r agyStart
		if err := rows.Scan(&ref, &r.conversation, &r.proc.pid, &r.proc.start); err != nil {
			return nil, err
		}
		out[ref] = r
	}
	return out, rows.Err()
}

func (s *state) saveAgyStart(ref string, r agyStart) error {
	_, err := s.db.Exec(`INSERT INTO agy_starts(start_ref,conversation_id,pid,process_start) VALUES(?,?,?,?)
ON CONFLICT(start_ref) DO UPDATE SET conversation_id=excluded.conversation_id, pid=excluded.pid, process_start=excluded.process_start`,
		ref, r.conversation, r.proc.pid, r.proc.start)
	return err
}

func (s *state) dropAgyStart(ref string) error {
	_, err := s.db.Exec(`DELETE FROM agy_starts WHERE start_ref=?`, ref)
	return err
}

// agyStartConversation is "" for a start with no record.
func (s *state) agyStartConversation(ref string) (string, error) {
	var id string
	err := s.db.QueryRow(`SELECT conversation_id FROM agy_starts WHERE start_ref=?`, ref).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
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

// noteAgyHolder records that the process had a hook of the conversation, or,
// with a zero time, that its command line names it.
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

// recoverAgy registers the conversations of live agy processes the daemon has
// no record of, as far as they are certain. It never picks between candidates.
func (a *agyAdapter) recoverAgy(summaries map[string]agySummary) {
	a.pruneHolders()
	// A subagent's hook is better evidence than a command line, which keeps
	// naming the conversation the process started with.
	a.recoverParents(summaries)
	a.recoverNamed(summaries)
	a.failOver(summaries)
}

// recoverAt records a conversation found in a process with no hook. Its main
// loop may be at work, so only the screen can prove the prompt free: that is
// what a Stop with fullyIdle false asks for.
func (a *agyAdapter) recoverAt(id string, p agyProc, startRef string) {
	cwd := agyProcessCwd(p.pid)
	if cwd == "" || a.d.agyWorkerConversation(id) || a.d.workerForPeer(p.pid) != nil {
		return
	}
	a.d.mu.Lock()
	defer a.d.mu.Unlock()
	if a.d.agyEvents == nil {
		a.d.agyEvents = make(map[string]antigravityEvent)
	}
	a.d.agyEvents[id] = antigravityEvent{ConversationID: id, WorkspacePaths: []string{cwd}, Event: "Stop", Time: time.Now(),
		StartRef: startRef, Started: true, PID: p.pid, ProcessStart: p.start, Found: true}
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

// recoverParents brings back the main conversation of a subagent that hooks
// from a process that shows no main conversation.
func (a *agyAdapter) recoverParents(summaries map[string]agySummary) {
	events := a.events()
	for id, e := range events {
		if !e.Started || !summaries[id].subagent() {
			continue
		}
		root := agyRootConversation(summaries, id)
		if root == "" {
			continue
		}
		if parent := events[root]; parent.Started && parent.proc().live() {
			continue
		}
		if _, busy := a.d.agyShown(summaries)[e.proc()]; busy || !e.proc().live() {
			continue
		}
		a.recoverAt(root, e.proc(), e.StartRef)
	}
}

// agyRootConversation is the main conversation a subagent belongs to, or ""
// when agy's data does not name it.
func agyRootConversation(summaries map[string]agySummary, id string) string {
	seen := map[string]bool{}
	for summaries[id].subagent() {
		if seen[id] {
			return ""
		}
		seen[id] = true
		id = summaries[id].parent
	}
	return id
}

// recoverNamed registers the agy processes whose command line says which
// conversation they run: --conversation, or the settings file of a start.
func (a *agyAdapter) recoverNamed(summaries map[string]agySummary) {
	named := map[string][]agyProc{}
	refs := map[string]string{}
	for _, pid := range (*agyProcesses.Load())() {
		if agyProcessName(pid) != "agy" {
			continue
		}
		args := agyProcessArgs(pid)
		if !agyArgs(args) || agyHeadless(args) {
			continue
		}
		id, ref := agyArgsValue(args, "--conversation"), ""
		if id == "" {
			if ref = a.d.agyStartRef(args); ref != "" && a.d.st != nil {
				var err error
				if id, err = a.d.st.agyStartConversation(ref); err != nil {
					a.d.Logf("agy: cannot read start %s: %v", ref, err)
				}
			}
		}
		if id == "" || summaries[id].subagent() {
			continue
		}
		if p := (agyProc{pid, agyProcessStart(pid)}); p.start != "" {
			named[id] = append(named[id], p)
			refs[id] = ref
		}
	}
	for id, procs := range named {
		shown := a.d.agyShown(summaries)
		// A process that had a later hook elsewhere has left the conversation
		// its command line names.
		procs = slices.DeleteFunc(procs, func(p agyProc) bool { c, ok := shown[p]; return ok && c.id != id })
		a.d.mu.Lock()
		e := a.d.agyEvents[id]
		a.d.mu.Unlock()
		switch {
		case e.Started && e.proc().live():
			for _, p := range procs {
				a.d.noteAgyHolder(id, p, time.Time{})
			}
		case len(procs) == 1:
			a.recoverAt(id, procs[0], refs[id])
		}
	}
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
// process that holds it.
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

// noteStarts records the conversation each started process shows now. wait are
// the conversations that may still turn out to be subagents.
func (a *agyAdapter) noteStarts(shown map[agyProc]agyShownConv, wait map[string]time.Time) {
	if a.d.st == nil {
		return
	}
	for p, c := range shown {
		if _, ok := wait[c.id]; ok {
			continue
		}
		ref := a.d.agyStartRef(processArgs(p.pid))
		r := agyStart{c.id, p}
		if ref == "" || a.starts[ref] == r || !p.live() {
			continue
		}
		if err := a.d.st.saveAgyStart(ref, r); err != nil {
			a.d.Logf("agy: cannot save start %s: %v", ref, err)
			continue
		}
		a.starts[ref] = r
	}
}

// dropStarts forgets the start records whose process is gone. One stays while a
// saved row names its conversation.
func (a *agyAdapter) dropStarts() {
	for ref, r := range a.starts {
		if _, saved := a.saved[r.conversation]; saved || r.proc.live() {
			continue
		}
		if err := a.d.st.dropAgyStart(ref); err != nil {
			a.d.Logf("agy: cannot forget start %s: %v", ref, err)
			continue
		}
		delete(a.starts, ref)
	}
}

// loadStarts reads the start records an earlier daemon left.
func (a *agyAdapter) loadStarts() {
	if a.d.st == nil {
		return
	}
	starts, err := a.d.st.agyStarts()
	if err != nil {
		a.d.Logf("agy: cannot read start records: %v", err)
		return
	}
	a.starts = starts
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
			// The prompt is free text.
			i++
		}
	}
	return false
}

// agyArgsValue is the argument after flag, or "".
func agyArgsValue(args []string, flag string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			return args[i+1]
		}
	}
	return ""
}

// agyStartRef is the agent-net start whose settings file the command line
// passes, or "".
func (d *Daemon) agyStartRef(args []string) string {
	path := agyArgsValue(args, "--settings")
	ref := strings.TrimSuffix(filepath.Base(path), ".json")
	if !strings.HasPrefix(ref, "start_") || path != agySettingsPath(d.cfg.StateDir, ref) {
		return ""
	}
	return ref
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
