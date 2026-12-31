package daemon

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// A stop is final. The stopped session is kept in worker_no_restart, so no
// message starts it again; the gateway drops what waits for it. A
// continue makes a new worker and is the one way to run the task again; the
// worker it continues is kept there too, so a message to the old session does
// not run a second copy next to the new one.

const (
	noRestartStopped   = "stopped"
	noRestartContinued = "continued"
	noRestartExpired   = "expired"
)

func (s *state) markExpired(sessionID string) error {
	if sessionID == "" {
		return nil
	}
	_, err := s.db.Exec(`INSERT OR IGNORE INTO worker_no_restart(session_id, why, at) VALUES(?,?,?)`,
		sessionID, noRestartExpired, time.Now().UnixNano())
	return err
}

func (s *state) markNoRestart(sessionID, why string) error {
	if sessionID == "" {
		return nil
	}
	_, err := s.db.Exec(`INSERT INTO worker_no_restart(session_id, why, at) VALUES(?,?,?)
		ON CONFLICT(session_id) DO UPDATE SET why=CASE WHEN worker_no_restart.why=? THEN worker_no_restart.why ELSE excluded.why END`,
		sessionID, why, time.Now().UnixNano(), noRestartStopped)
	return err
}

// noRestart says why a worker session may not run again, or "".
func (s *state) noRestart(sessionID string) string {
	var why string
	_ = s.db.QueryRow(`SELECT why FROM worker_no_restart WHERE session_id=?`, sessionID).Scan(&why)
	return why
}

// noRestartReason is the refusal for a worker session that may not run again.
func noRestartReason(sessionID, why string) string {
	switch why {
	case noRestartStopped:
		return fmt.Sprintf("worker %s was stopped, so it does not start again; continue it with agent_worker_continue to run its task again", sessionID)
	case noRestartContinued:
		return fmt.Sprintf("worker %s was continued as a new worker, so it does not start again; send your message to the new worker", sessionID)
	case noRestartExpired:
		return fmt.Sprintf("worker %s conversation expired and its local folder was removed; its git branch is still kept. Start a new worker with the old worker's branch as base to carry on", sessionID)
	}
	return ""
}

// resumeRefusal says why an ended worker cannot start again for a message,
// or "".
func (d *Daemon) resumeRefusal(row workerRow) string {
	if why := d.st.noRestart(row.SessionID); why != "" {
		return noRestartReason(row.SessionID, why)
	}
	if row.EndedReason != protocol.StopHandback || !row.Resumable {
		return fmt.Sprintf("worker %s ended with reason %s, so it cannot be started again: only a worker that ended after its hand-back can", row.SessionID, row.EndedReason)
	}
	return ""
}

// claimRelaunch takes the right to start a new run from worker id: a resume
// of its session, or a continue into a new worker. A second claim is refused
// until release is called, so a message and a continue cannot run two copies.
func (d *Daemon) claimRelaunch(id, session, kind string) (release func(), err error) {
	d.wmu.Lock()
	defer d.wmu.Unlock()
	if other, busy := d.relaunching[id]; busy {
		if other == noRestartContinued {
			return nil, fmt.Errorf("worker %s is being continued as a new worker now; send your message to the new worker", session)
		}
		return nil, fmt.Errorf("worker %s is starting again for a message now; wait for it to end, or stop it first", session)
	}
	if d.relaunching == nil {
		d.relaunching = make(map[string]string)
	}
	d.relaunching[id] = kind
	return func() {
		d.wmu.Lock()
		delete(d.relaunching, id)
		d.wmu.Unlock()
	}, nil
}

// stopWorkerSession handles "worker.kill" from the gateway. A stop of a
// session this machine no longer runs still marks it stopped and ends what is
// left of it, and answers ok.
func (d *Daemon) stopWorkerSession(k protocol.WorkerKill, validate ...bool) error {
	sessionID := k.Session
	if len(validate) > 0 && validate[0] {
		return nil
	}
	if err := d.st.markNoRestart(sessionID, noRestartStopped); err != nil {
		return err
	}
	if w := d.workerBySession(sessionID); w != nil {
		d.endWorker(w, protocol.StopRequested)
	}
	row, ok, err := d.st.workerBySession(sessionID)
	if err != nil || !ok {
		return err
	}
	if row.Resumable {
		row.Resumable = false
		if err := d.st.saveWorker(row); err != nil {
			d.Logf("worker %s: save stop: %v", row.ID, err)
		}
	}
	if n := d.killWorkerLeftoverProcesses(row); n > 0 {
		d.Logf("worker.stop_processes session=%s harness=%s ended=%d", sessionID, row.Harness, n)
	}
	return nil
}

type workerCleanupOps struct {
	self, uid int
	list      func() []int
	table     func() (map[int]procView, error)
	cwds      func([]int) map[int]string
	args      func(int) []string
	view      func(int) (procView, error)
	active    func(int) bool
	started   func(int) bool
	token     func(int) (string, bool)
	signal    func(int, syscall.Signal) error
	log       func(string, ...any)
	grace     time.Duration
}

// killWorkerLeftoverProcesses ends the processes left from an ended worker's
// session: a view of its conversation (agy --conversation <id>, an opencode
// --server --session <id>), or a program still running in its worktree. Only
// processes of this user are touched. Worktree processes include descendants;
// session views outside the worktree must have been started by agent-net.
// A live worker's process is never one of them. It returns how many it ended.
func (d *Daemon) killWorkerLeftoverProcesses(row workerRow) int {
	if d.workerWorktreeInUse(row) {
		return 0
	}
	self := os.Getpid()
	if row.Worktree != "" {
		row.Worktree = filepath.Clean(row.Worktree)
		if resolved, err := filepath.EvalSymlinks(row.Worktree); err == nil {
			row.Worktree = resolved
		}
	}
	return killWorkerLeftoverWith(row, workerCleanupOps{
		self: self, uid: os.Getuid(), list: processList, table: readProcTable, cwds: processCWDs,
		args: processArgs, view: readProcView,
		active:  func(pid int) bool { w := d.workerForPeer(pid); return w != nil && w.id != row.ID },
		started: func(pid int) bool { return d.startedByAgentNet(pid, self) },
		token:   procToken, signal: syscall.Kill, log: d.Logf, grace: d.workerSettings("").KillGrace,
	})
}

func killWorkerLeftoverWith(row workerRow, ops workerCleanupOps) int {
	self, uid, worktree := ops.self, ops.uid, row.Worktree
	type target struct {
		pid   int
		token string
	}
	var pids []int
	for _, pid := range ops.list() {
		if pid > 1 && pid != self {
			pids = append(pids, pid)
		}
	}
	// One read for every folder: on macOS each read is an lsof call.
	var cwds map[int]string
	var table map[int]procView
	if worktree != "" {
		var err error
		table, err = ops.table()
		if err != nil {
			ops.log("worker.cleanup_processes: process scan: %v", err)
			return 0
		}
		cwds = ops.cwds(pids)
	}
	var targets []target
	tree := map[int]string{}
	protectedTree := map[int]bool{}
	if worktree != "" {
		if table != nil {
			protected := map[int]bool{}
			// Only query process groups for processes in a candidate tree.
			candidates := workerLeftoverTree(table, cwds, worktree, uid, self, nil)
			for _, pid := range candidates {
				for p, depth := pid, 0; p > 1 && depth < len(table); depth++ {
					if ops.active(p) {
						protected[pid] = true
						break
					}
					v, ok := table[p]
					if !ok {
						break
					}
					p = v.PPID
				}
			}
			for _, pid := range candidates {
				protectedTree[pid] = true
			}
			for _, pid := range workerLeftoverTree(table, cwds, worktree, uid, self, protected) {
				tree[pid] = table[pid].Token
				delete(protectedTree, pid)
			}
		}
	}
	for _, pid := range pids {
		if protectedTree[pid] {
			continue
		}
		if tree[pid] == "" && !sessionLeftover(ops.args(pid), "", row.NativeID, "") {
			continue
		}
		if v, err := ops.view(pid); err != nil || v.UID != uid || v.Zombie {
			continue
		}
		if ops.active(pid) {
			continue // a live worker, possibly the worker that continues this one
		}
		if tree[pid] == "" && !ops.started(pid) {
			continue
		}
		tok, live := ops.token(pid)
		if !live || tok == "" || (tree[pid] != "" && tree[pid] != tok) {
			continue
		}
		targets = append(targets, target{pid, tok})
	}
	same := func(t target) bool { now, live := ops.token(t.pid); return live && now == t.token }
	for _, t := range targets {
		if same(t) {
			_ = ops.signal(t.pid, syscall.SIGTERM)
		}
	}
	deadline := time.Now().Add(ops.grace)
	for time.Now().Before(deadline) {
		left := false
		for _, t := range targets {
			left = left || same(t)
		}
		if !left {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, t := range targets {
		if same(t) {
			_ = ops.signal(t.pid, syscall.SIGKILL)
		}
	}
	return len(targets)
}

// sessionLeftover says whether a process belongs to the stopped session: its
// command line names the session's native ID, or it runs in the worktree.
func sessionLeftover(args []string, cwd, native, worktree string) bool {
	if native != "" {
		for _, a := range args {
			if a == native || strings.HasSuffix(a, "="+native) {
				return true
			}
		}
	}
	if worktree == "" || cwd == "" {
		return false
	}
	cwd = filepath.Clean(strings.TrimSuffix(cwd, " (deleted)"))
	return cwd == worktree || strings.HasPrefix(cwd, worktree+string(filepath.Separator))
}

func (d *Daemon) workerWorktreeInUse(row workerRow) bool {
	if row.Worktree == "" {
		return false
	}
	d.wmu.Lock()
	defer d.wmu.Unlock()
	for _, w := range d.workers {
		if w.id != row.ID && w.worktree != "" && filepath.Clean(w.worktree) == filepath.Clean(row.Worktree) {
			return true
		}
	}
	return false
}

// workerLeftoverTree selects worktree roots and their descendants. A protected
// process protects its descendants, even if they run in a different group.
func workerLeftoverTree(table map[int]procView, cwds map[int]string, worktree string, uid, self int, protected map[int]bool) []int {
	children := make(map[int][]int)
	var roots []int
	for pid, v := range table {
		children[v.PPID] = append(children[v.PPID], pid)
		if sessionLeftover(nil, cwds[pid], "", worktree) {
			roots = append(roots, pid)
		}
	}
	blocked := map[int]bool{}
	var block func(int)
	block = func(pid int) {
		if blocked[pid] {
			return
		}
		blocked[pid] = true
		for _, child := range children[pid] {
			block(child)
		}
	}
	reachable := map[int]bool{}
	var mark func(int)
	mark = func(pid int) {
		if reachable[pid] {
			return
		}
		reachable[pid] = true
		for _, child := range children[pid] {
			mark(child)
		}
	}
	for _, root := range roots {
		mark(root)
	}
	for pid := range reachable {
		if table[pid].UID != uid {
			block(pid)
		}
	}
	for pid := range protected {
		block(pid)
	}
	seen := map[int]bool{}
	var result []int
	var visit func(int)
	visit = func(pid int) {
		if seen[pid] {
			return
		}
		seen[pid] = true
		v, ok := table[pid]
		if !ok || pid <= 1 || pid == self || v.UID != uid || v.Zombie || blocked[pid] {
			return
		}
		result = append(result, pid)
		for _, child := range children[pid] {
			visit(child)
		}
	}
	for _, root := range roots {
		visit(root)
	}
	return result
}

// startedByAgentNet says whether pid descends from this daemon or from
// agent-net's own herdr server, where views asked from other machines run.
func (d *Daemon) startedByAgentNet(pid, self int) bool {
	for p, depth := pid, 0; p > 1 && depth < 64; depth++ {
		if p == self {
			return true
		}
		if h, ok := herdrServerArgs(processArgs(p)); ok {
			// The daemon starts agent-net's server as `herdr --session
			// agent-net server`, and herdr picks the socket itself, so those
			// arguments carry none. The session name alone identifies it. Any
			// other server is the owner's.
			if h.session == agentNetHerdrSession {
				return true
			}
			return d.isAgentNetHerdr(h.bin, h.socket)
		}
		parent, err := processParentPID(p)
		if err != nil {
			return false
		}
		p = parent
	}
	return false
}

// workerStopResult is the caller's answer to a stop. A stop the worker's
// machine has not had yet is still a stop: the gateway marked the worker
// stopped. The answer says it is pending, with the gateway's note.
func workerStopResult(session string, raw json.RawMessage) protocol.WorkerStopResult {
	var a struct {
		Pending bool   `json:"pending"`
		Note    string `json:"note"`
	}
	_ = json.Unmarshal(raw, &a)
	return protocol.WorkerStopResult{Session: session, Stopped: true, Pending: a.Pending, Note: a.Note}
}
