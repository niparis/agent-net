package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/usage"
)

const orphanGrace = time.Hour

type orphanRecord struct {
	id, path, sessionID string
	ended               time.Time
}

func (d *Daemon) sweepOrphans(ctx context.Context, now time.Time) {
	if d.st == nil {
		return
	}
	d.sweepOrphansWith(ctx, now, workerCleanupOps{
		self: os.Getpid(), uid: os.Getuid(), table: processTable, cwds: processCWDs, args: processArgs,
		view: readProcView, token: procToken, signal: syscall.Kill, log: d.Logf,
		grace: d.workerSettings("").KillGrace,
	})
}

// orphanWorktrees are the durable evidence of a worker's end. Records for a
// resumed worker are removed when its new run is saved.
func (s *state) orphanWorktrees() ([]orphanRecord, error) {
	return querySlice(s.db, `SELECT worker_id,path,ended_at FROM cleanup_worktrees`, func(scan func(...any) error) (orphanRecord, error) {
		var r orphanRecord
		var ended int64
		if err := scan(&r.id, &r.path, &ended); err != nil {
			return r, err
		}
		if ended > 0 {
			r.ended = time.Unix(0, ended)
		}
		return r, nil
	})
}

// liveWorktree checks both workers and discovered sessions, including a
// session resumed in the same folder under a different worker id.
func (d *Daemon) liveWorktree(r orphanRecord) bool {
	d.wmu.Lock()
	var worktrees []string
	for _, w := range d.workers {
		if w.id == r.id {
			d.wmu.Unlock()
			return true
		}
		worktrees = append(worktrees, w.worktree)
	}
	d.wmu.Unlock()
	for _, path := range worktrees {
		if path != "" && sameDir(path, r.path) {
			return true
		}
	}
	d.mu.Lock()
	var paths []string
	for _, s := range d.sessions {
		paths = append(paths, s.info.Cwd)
	}
	d.mu.Unlock()
	for _, path := range paths {
		if processCWDWithin(path, r.path) {
			return true
		}
	}
	return false
}

// liveSessionInCWD protects a temp-folder process when a registered session
// uses that folder, even if the process has already been reparented.
func (d *Daemon) liveSessionInCWD(cwd string) bool {
	d.mu.Lock()
	var paths []string
	for _, s := range d.sessions {
		paths = append(paths, s.info.Cwd)
	}
	d.mu.Unlock()
	for _, path := range paths {
		if path != "" && (processCWDWithin(cwd, path) || processCWDWithin(path, cwd)) {
			return true
		}
	}
	return false
}

// Resolve aliases before comparing folders, so a symlink cannot hide a live
// session or make a process outside the folder look like it is inside.
func processCWDWithin(cwd, folder string) bool {
	if cwd == "" || folder == "" {
		return false
	}
	cwd = strings.TrimSuffix(cwd, " (deleted)")
	if real, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = real
	}
	if real, err := filepath.EvalSymlinks(folder); err == nil {
		folder = real
	}
	return sessionLeftover(nil, cwd, "", folder)
}

func (d *Daemon) workerTempRoot(cwd string) string {
	for _, root := range []string{d.namedWorkerTmp(), workerTmpDiskDir, workerTmpShmDir} {
		if root == "" {
			continue
		}
		if sessionLeftover(nil, cwd, "", filepath.Clean(root)) {
			return filepath.Clean(root)
		}
		if real, err := filepath.EvalSymlinks(root); err == nil && sessionLeftover(nil, cwd, "", real) {
			return real
		}
	}
	return ""
}

func (d *Daemon) sweepOrphansWith(ctx context.Context, now time.Time, ops workerCleanupOps) {
	records, err := d.st.orphanWorktrees()
	if err != nil {
		ops.log("process.sweep error=%q", err)
		return
	}
	ended := map[string]orphanRecord{}
	for _, r := range records {
		if !r.ended.IsZero() && now.Sub(r.ended) > orphanGrace && d.workerIDFromCWD(r.path) == r.id {
			ended[r.id] = r
		}
	}
	sessionRecords, err := querySlice(d.st.db, `SELECT marker,session_id,ended_at FROM cleanup_sessions WHERE ended_at>0`, func(scan func(...any) error) (orphanRecord, error) {
		var r orphanRecord
		var at int64
		err := scan(&r.id, &r.sessionID, &at)
		r.ended = time.Unix(0, at)
		return r, err
	})
	if err != nil {
		ops.log("process.sweep error=%q", err)
		return
	}
	sessions := map[string]orphanRecord{}
	for _, r := range sessionRecords {
		if now.Sub(r.ended) > orphanGrace {
			sessions[r.id] = r
		}
	}
	if ctx.Err() != nil {
		return
	}
	table, err := ops.table()
	if err != nil {
		ops.log("process.sweep error=%q", err)
		return
	}
	lookup := func(pid int) (procView, error) {
		if p, ok := table[pid]; ok {
			return p, nil
		}
		return procView{}, os.ErrNotExist
	}
	roster, _ := d.claudeRosterStatus(now, lookup)
	dead := d.deadOpenCodeCandidates(ctx, now, table, ops)
	var candidates []usage.MachineProc
	var pids []int
	for pid, p := range table {
		if pid > 1 && pid != ops.self && (p.PPID == 1 || dead[pid].base != "") && p.UID == ops.uid && p.EUID == ops.uid && !p.Zombie && p.Token != "" {
			candidates = append(candidates, usage.MachineProc{PID: pid, PPID: p.PPID, Args: p.Command})
			pids = append(pids, pid)
		}
	}
	cwds := ops.cwds(pids)
	owners := d.attributeProcsWithCWD(candidates, roster, nil, func([]int) map[int]string { return cwds })
	type target struct {
		proc    procView
		row     orphanRecord
		folder  string
		temp    bool
		session bool
		owner   string
		dead    deadOpenCodeClient
	}
	var targets []target
	for i, p := range candidates {
		v := table[p.PID]
		if unmarkedOpenCodeClient(p.PID, ops) {
			continue
		}
		if c := dead[p.PID]; c.base != "" && d.processRefusalWith(v, roster, lookup) == "" {
			v.Token = startToken(v.Token)
			targets = append(targets, target{proc: v, dead: c, owner: "opencode_client"})
			continue
		}
		marker := processEnvVar(p.PID, "AGENT_NET_SESSION")
		if marker != "" {
			if r, ok := sessions[marker]; ok && !v.Started.IsZero() && !v.Started.After(r.ended) && !d.sessionMarkerLive(r.sessionID) && d.processRefusalWith(v, roster, lookup) == "" {
				v.Token = startToken(v.Token)
				targets = append(targets, target{proc: v, row: r, session: true, owner: "session=" + r.sessionID})
			}
			continue
		}
		o := owners[i]
		folder, isTemp, id := "", false, ""
		if o.kind == protocol.ProcOwnerWorker && o.rule == ruleWorktreeCWD {
			id = o.id
		} else if o.kind == protocol.ProcOwnerOther {
			if folder = d.workerTempRoot(cwds[p.PID]); folder != "" {
				id, isTemp = processEnvVar(p.PID, "AGENT_NET_WORKER"), true
			}
		}
		r, ok := ended[id]
		if !isTemp {
			folder = r.path
		}
		if !ok || v.Started.IsZero() || v.Started.After(r.ended) || !processCWDWithin(cwds[p.PID], folder) || d.liveWorktree(r) || (isTemp && d.liveSessionInCWD(cwds[p.PID])) || d.processRefusalWith(v, roster, lookup) != "" {
			continue
		}
		v.Token = startToken(v.Token)
		targets = append(targets, target{proc: v, row: r, folder: folder, temp: isTemp, owner: "worker=" + r.id})
	}
	// Re-read identity, cwd, live ownership and the end record before each
	// signal, because a session may have resumed since the snapshot.
	valid := func(t target) bool {
		if ctx.Err() != nil || unmarkedOpenCodeClient(t.proc.PID, ops) || (t.session && d.sessionMarkerLive(t.row.sessionID)) || (!t.session && t.dead.base == "" && d.liveWorktree(t.row)) {
			return false
		}
		if t.dead.base != "" {
			v, err := ops.view(t.proc.PID)
			if err != nil || startToken(v.Token) != t.proc.Token || v.UID != ops.uid || v.EUID != ops.uid || v.Zombie || !t.dead.matches(v.PID, ops) {
				return false
			}
			currentRoster, _ := d.claudeRosterStatus(time.Now(), ops.view)
			if d.processRefusalWith(v, currentRoster, ops.view) != "" || !openCodePortDead(ctx, t.dead.base) {
				return false
			}
			tok, alive := ops.token(v.PID)
			return alive && tok == t.proc.Token
		}
		var path string
		var endedAt int64
		query := `SELECT path,ended_at FROM cleanup_worktrees WHERE worker_id=?`
		if t.session {
			query = `SELECT session_id,ended_at FROM cleanup_sessions WHERE marker=?`
		}
		expected := filepath.Clean(t.row.path)
		if t.session {
			expected = t.row.sessionID
		}
		if err := d.st.db.QueryRow(query, t.row.id).Scan(&path, &endedAt); err != nil || ((!t.session && filepath.Clean(path) != expected) || (t.session && path != expected)) || endedAt != t.row.ended.UnixNano() {
			return false
		}
		v, err := ops.view(t.proc.PID)
		if err != nil || startToken(v.Token) != t.proc.Token || v.PPID != 1 || v.UID != ops.uid || v.EUID != ops.uid || v.Zombie {
			return false
		}
		cwd := ops.cwds([]int{v.PID})[v.PID]
		currentRoster, _ := d.claudeRosterStatus(time.Now(), ops.view)
		if d.processRefusalWith(v, currentRoster, ops.view) != "" || (t.session && processEnvVar(v.PID, "AGENT_NET_SESSION") != t.row.id) || (!t.session && !processCWDWithin(cwd, t.folder)) || (t.temp && (processEnvVar(v.PID, "AGENT_NET_WORKER") != t.row.id || d.liveSessionInCWD(cwd))) {
			return false
		}
		tok, alive := ops.token(v.PID)
		return alive && tok == t.proc.Token
	}
	var sent []target
	for _, t := range targets {
		if valid(t) {
			if err := ops.signal(t.proc.PID, syscall.SIGTERM); err == nil {
				sent = append(sent, t)
			} else {
				ops.log("process.sweep pid=%d %s command=%q error=%q", t.proc.PID, t.owner, clipText(cleanLine(t.proc.Command), processCommandMax), err)
			}
		}
	}
	deadline := time.Now().Add(ops.grace)
	for ctx.Err() == nil && time.Now().Before(deadline) {
		live := false
		for _, t := range sent {
			tok, ok := ops.token(t.proc.PID)
			live = live || (ok && tok == t.proc.Token)
		}
		if !live {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	for _, t := range sent {
		outcome := "stopped_term"
		if tok, alive := ops.token(t.proc.PID); alive && tok == t.proc.Token {
			outcome = "still_running"
			if valid(t) {
				if err := ops.signal(t.proc.PID, syscall.SIGKILL); err == nil {
					outcome = "sigkill_sent"
				} else {
					outcome = "sigkill_failed: " + err.Error()
				}
			}
		}
		ops.log("process.sweep pid=%d %s command=%q outcome=%q", t.proc.PID, t.owner, clipText(cleanLine(t.proc.Command), processCommandMax), outcome)
	}
}

// A reconnected session clears its end record too, but check current ownership
// before each signal so discovery cannot race a sweep's snapshot.
func (d *Daemon) sessionMarkerLive(id string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, s := range d.sessions {
		if s.sessionID == id && !s.ownerStopped && s.info.Status != "exited" {
			return true
		}
	}
	return false
}
