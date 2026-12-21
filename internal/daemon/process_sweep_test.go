package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

type sweepFixture struct {
	d       *Daemon
	ops     workerCleanupOps
	now     time.Time
	root    string
	path    string
	proc    procView
	signals []syscall.Signal
}

func newSweepFixture(t *testing.T) *sweepFixture {
	t.Helper()
	d, st, root := newStateCleanupDaemon(t)
	d.cfg.claudeRosterPath = os.DevNull
	f := &sweepFixture{d: d, now: time.Now(), root: root, path: filepath.Join(root, "worktrees", "w_old")}
	if err := os.MkdirAll(f.path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`INSERT INTO cleanup_worktrees(worker_id,project,path,branch,ended_at) VALUES(?,?,?,?,?)`, "w_old", root, f.path, "agent-net/w_old", f.now.Add(-2*time.Hour).UnixNano()); err != nil {
		t.Fatal(err)
	}
	f.proc = procView{PID: 401, PPID: 1, UID: os.Getuid(), EUID: os.Getuid(), Token: "run", Started: f.now.Add(-3 * time.Hour), Command: "fake process"}
	f.ops = workerCleanupOps{
		self: os.Getpid(), uid: os.Getuid(),
		table:  func() (map[int]procView, error) { return map[int]procView{401: f.proc}, nil },
		cwds:   func([]int) map[int]string { return map[int]string{401: f.path} },
		view:   func(int) (procView, error) { return f.proc, nil },
		token:  func(int) (string, bool) { return f.proc.Token, true },
		signal: func(_ int, sig syscall.Signal) error { f.signals = append(f.signals, sig); return nil },
		log:    func(string, ...any) {},
	}
	return f
}

func TestSweepProtectsSessionUsingSymlinkedWorktree(t *testing.T) {
	f := newSweepFixture(t)
	link := filepath.Join(t.TempDir(), "state-link")
	if err := os.Symlink(f.root, link); err != nil {
		t.Fatal(err)
	}
	f.d.sessions = map[string]*localSession{"live": {info: protocol.SessionInfo{PID: 499, Cwd: filepath.Join(link, "worktrees", "w_old")}}}
	f.d.sweepOrphansWith(context.Background(), f.now, f.ops)
	if len(f.signals) != 0 {
		t.Fatalf("live session's worktree was signalled: %v", f.signals)
	}
}

func TestSweepMatchesResolvedWorktreePath(t *testing.T) {
	f := newSweepFixture(t)
	link := filepath.Join(t.TempDir(), "state-link")
	if err := os.Symlink(f.root, link); err != nil {
		t.Fatal(err)
	}
	f.d.cfg.StateDir = link
	path := filepath.Join(link, "worktrees", "w_old")
	if _, err := f.d.st.db.Exec(`UPDATE cleanup_worktrees SET path=? WHERE worker_id=?`, path, "w_old"); err != nil {
		t.Fatal(err)
	}
	alive := true
	f.ops.token = func(int) (string, bool) { return f.proc.Token, alive }
	f.ops.signal = func(_ int, sig syscall.Signal) error { f.signals = append(f.signals, sig); alive = false; return nil }
	f.d.sweepOrphansWith(context.Background(), f.now, f.ops)
	if !reflect.DeepEqual(f.signals, []syscall.Signal{syscall.SIGTERM}) {
		t.Fatalf("signals for resolved worktree: %v", f.signals)
	}
}

func TestSweepRechecksClaudeRosterBeforeEscalation(t *testing.T) {
	f := newSweepFixture(t)
	roster := claudeRoster{UpdatedAt: f.now.UnixMilli(), Workers: map[string]claudeWorker{}}
	f.d.cfg.readClaudeRosterFile = func(string) ([]byte, error) { return json.Marshal(roster) }
	f.ops.signal = func(_ int, sig syscall.Signal) error {
		f.signals = append(f.signals, sig)
		if sig == syscall.SIGTERM {
			roster.Workers["live"] = claudeWorker{PID: f.proc.PID}
		}
		return nil
	}
	f.d.sweepOrphansWith(context.Background(), f.now, f.ops)
	if !reflect.DeepEqual(f.signals, []syscall.Signal{syscall.SIGTERM}) {
		t.Fatalf("signals after session became live: %v", f.signals)
	}
}

func TestSweepStopsOnlyOldOrphansOfEndedWorkers(t *testing.T) {
	d, st, root := newStateCleanupDaemon(t)
	d.cfg.claudeRosterPath = os.DevNull
	now := time.Now()
	paths := map[int]string{}
	for i, id := range []string{"w_old", "w_live", "w_recent"} {
		path := filepath.Join(root, "worktrees", id)
		ended := now.Add(-2 * time.Hour)
		if id == "w_recent" {
			ended = now.Add(-30 * time.Minute)
		}
		if _, err := st.db.Exec(`INSERT INTO cleanup_worktrees(worker_id,project,path,branch,ended_at) VALUES(?,?,?,?,?)`, id, root, path, "agent-net/"+id, ended.UnixNano()); err != nil {
			t.Fatal(err)
		}
		paths[401+i] = filepath.Join(path, "src")
	}
	paths[404] = filepath.Join(root, "elsewhere")
	d.cfg.WorkerTmp = filepath.Join(root, "worker-tmp")
	paths[405], paths[406] = filepath.Join(d.cfg.WorkerTmp, "owned"), filepath.Join(d.cfg.WorkerTmp, "unknown")
	d.sessions = map[string]*localSession{"live": {info: protocol.SessionInfo{PID: 499, Cwd: paths[402]}}}
	table := map[int]procView{}
	live := map[int]bool{}
	for pid := 401; pid <= 406; pid++ {
		table[pid] = procView{PID: pid, PPID: 1, UID: os.Getuid(), EUID: os.Getuid(), Token: fmt.Sprint(pid), Started: now.Add(-3 * time.Hour), Command: "fake process"}
		live[pid] = true
	}
	oldCWDs := processCWDs
	processCWDs = func([]int) map[int]string { return paths }
	t.Cleanup(func() { processCWDs = oldCWDs })
	oldEnv := setProcessEnviron(func(pid int) []string {
		if pid == 405 {
			return []string{"AGENT_NET_WORKER=w_old"}
		}
		return nil
	})
	t.Cleanup(func() { setProcessEnviron(oldEnv) })
	var signalled []int
	var logs []string
	ops := workerCleanupOps{
		self: os.Getpid(), uid: os.Getuid(),
		table: func() (map[int]procView, error) { return table, nil },
		cwds:  func([]int) map[int]string { return paths },
		view:  func(pid int) (procView, error) { return table[pid], nil },
		token: func(pid int) (string, bool) { return table[pid].Token, live[pid] },
		signal: func(pid int, sig syscall.Signal) error {
			if sig != syscall.SIGTERM {
				t.Fatalf("unexpected signal %v", sig)
			}
			signalled = append(signalled, pid)
			live[pid] = false
			return nil
		},
		log: func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) },
	}
	d.sweepOrphansWith(context.Background(), now, ops)
	sort.Ints(signalled)
	if !reflect.DeepEqual(signalled, []int{401, 405}) {
		t.Fatalf("signalled %v, want old worktree and identified temp orphans", signalled)
	}
	if len(logs) != 2 || !strings.Contains(strings.Join(logs, "\n"), "pid=401") || !strings.Contains(strings.Join(logs, "\n"), "pid=405") || !strings.Contains(logs[0], "w_old") || !strings.Contains(logs[0], "fake process") {
		t.Fatalf("sweep log: %v", logs)
	}
	for _, line := range logs {
		t.Log(line)
	}
}

func TestSweepStopsOnlyOldMarkedSessionOrphans(t *testing.T) {
	t.Setenv("LC_ALL", "C")
	t.Setenv("COLUMNS", "120")
	t.Setenv("LINES", "34")
	f := newSweepFixture(t)
	f.now = time.Unix(1800000000, 0)
	f.proc.Started = f.now.Add(-3 * time.Hour)
	if _, err := f.d.st.db.Exec(`UPDATE cleanup_worktrees SET ended_at=?`, f.now.Add(-2*time.Hour).UnixNano()); err != nil {
		t.Fatal(err)
	}
	for _, r := range []struct {
		marker, session string
		ended           time.Time
	}{
		{"launch_old", "s_old", f.now.Add(-2 * time.Hour)},
		{"launch_live", "s_live", time.Time{}},
		{"launch_recent", "s_recent", f.now.Add(-30 * time.Minute)},
	} {
		var ended int64
		if !r.ended.IsZero() {
			ended = r.ended.UnixNano()
		}
		if _, err := f.d.st.db.Exec(`INSERT INTO cleanup_sessions(marker,session_id,ended_at) VALUES(?,?,?)`, r.marker, r.session, ended); err != nil {
			t.Fatal(err)
		}
	}
	table := map[int]procView{}
	paths := map[int]string{}
	markers := map[int]string{401: "launch_old", 402: "launch_live", 403: "", 404: "launch_recent"}
	alive := map[int]bool{}
	for pid := range markers {
		p := f.proc
		p.PID = pid
		table[pid] = p
		paths[pid] = f.root
		alive[pid] = true
	}
	paths[402] = f.path
	oldEnv := setProcessEnviron(func(pid int) []string {
		if markers[pid] == "" {
			return nil
		}
		return []string{"AGENT_NET_SESSION=" + markers[pid]}
	})
	t.Cleanup(func() { setProcessEnviron(oldEnv) })
	f.ops.table = func() (map[int]procView, error) { return table, nil }
	f.ops.cwds = func([]int) map[int]string { return paths }
	f.ops.view = func(pid int) (procView, error) { return table[pid], nil }
	f.ops.token = func(pid int) (string, bool) { return table[pid].Token, alive[pid] }
	var signalled []int
	f.ops.signal = func(pid int, sig syscall.Signal) error {
		signalled = append(signalled, pid)
		alive[pid] = false
		return nil
	}
	frame := func(step string) {
		lines := []string{step, "PID    SESSION             STATE", "401    ended 2 hours ago   ", "402    live                ", "403    unmarked            ", "404    ended 30 minutes ago"}
		for i, pid := range []int{401, 402, 403, 404} {
			state := "running"
			if !alive[pid] {
				state = "stopped"
			}
			lines[i+2] = fmt.Sprintf("%-40s%s", lines[i+2], state)
		}
		lines = append(lines, "errors: none")
		for len(lines) < 34 {
			lines = append(lines, "")
		}
		for i := range lines {
			lines[i] = fmt.Sprintf("%-120s", lines[i])
		}
		t.Logf("frame 120x34, locale C, fixture clock 1800000000\n%s", strings.Join(lines, "\n"))
	}
	frame("step 1 - open process list")
	f.d.sweepOrphansWith(context.Background(), f.now, f.ops)
	frame("step 2 - run hourly cleanup")
	if !reflect.DeepEqual(signalled, []int{401}) {
		t.Fatalf("signalled %v, want only old marked session orphan", signalled)
	}
}

func TestSweepRechecksSessionEndBeforeEscalation(t *testing.T) {
	f := newSweepFixture(t)
	if _, err := f.d.st.db.Exec(`INSERT INTO cleanup_sessions(marker,session_id,ended_at) VALUES(?,?,?)`, "launch_old", "s_old", f.now.Add(-2*time.Hour).UnixNano()); err != nil {
		t.Fatal(err)
	}
	old := setProcessEnviron(func(int) []string { return []string{"AGENT_NET_SESSION=launch_old"} })
	t.Cleanup(func() { setProcessEnviron(old) })
	f.ops.signal = func(_ int, sig syscall.Signal) error {
		f.signals = append(f.signals, sig)
		_, err := f.d.st.db.Exec(`UPDATE cleanup_sessions SET ended_at=0 WHERE marker='launch_old'`)
		return err
	}
	f.d.sweepOrphansWith(context.Background(), f.now, f.ops)
	if !reflect.DeepEqual(f.signals, []syscall.Signal{syscall.SIGTERM}) {
		t.Fatalf("signals after resume: %v", f.signals)
	}
}

func TestLiveSessionUpsertDoesNotWriteCleanupSessions(t *testing.T) {
	f := newSweepFixture(t)
	r := protocol.StartedSession{ID: "launch_live", SessionID: "s_live", Harness: "claude"}
	f.d.recordStartedSession(r)
	f.d.sessions = map[string]*localSession{"live": {sessionID: r.SessionID}}
	if _, err := f.d.st.db.Exec(`CREATE TABLE cleanup_writes(n INTEGER); CREATE TRIGGER count_cleanup_update AFTER UPDATE ON cleanup_sessions BEGIN INSERT INTO cleanup_writes VALUES(1); END`); err != nil {
		t.Fatal(err)
	}
	var writes int
	f.d.cfg.testGatewayCall = func(context.Context, string, any) (json.RawMessage, bool, error) {
		return json.RawMessage(`{"session_id":"s_live"}`), true, nil
	}
	if _, err := f.d.call(context.Background(), "session.upsert", protocol.SessionUpsert{}); err != nil {
		t.Fatal(err)
	}
	if err := f.d.st.db.QueryRow(`SELECT count(*) FROM cleanup_writes`).Scan(&writes); err != nil {
		t.Fatal(err)
	}
	if writes != 0 {
		t.Fatalf("live upsert attempted %d cleanup writes", writes)
	}
}

func TestSessionProcessMarkerTracksEndAndResume(t *testing.T) {
	f := newSweepFixture(t)
	r := protocol.StartedSession{ID: "launch_old", SessionID: "s_old", Harness: "claude"}
	f.d.recordStartedSession(r)
	f.d.cfg.testGatewayCall = func(context.Context, string, any) (json.RawMessage, bool, error) {
		return json.RawMessage(`{"session_id":"s_old"}`), true, nil
	}
	f.d.removeSession(protocol.SessionRemove{SessionID: r.SessionID}, "")
	readEnd := func() int64 {
		t.Helper()
		var ended int64
		if err := f.d.st.db.QueryRow(`SELECT ended_at FROM cleanup_sessions WHERE marker=?`, r.ID).Scan(&ended); err != nil {
			t.Fatal(err)
		}
		return ended
	}
	ended := readEnd()
	if ended == 0 {
		t.Fatal("missing durable end")
	}
	f.d.recordStartedSession(r)
	if readEnd() != ended {
		t.Fatal("repeated start outcome erased the end")
	}
	f.d.sessions = map[string]*localSession{"live": {sessionID: r.SessionID}}
	r.Resumes = r.SessionID
	f.d.recordStartedSession(r)
	if readEnd() != 0 {
		t.Fatal("live registration did not clear the end")
	}
}

func TestExitedSessionRecordsOrphanCleanupEnd(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	c := startClaudeNode(t, g, shortSet)
	repo := newRepo(t, "shop")
	c.register(t, repo)
	native := "44444444-0000-4000-8000-000000000000"
	pid := fakeClaudeProcess(t)
	seedClaudeSessionFile(t, c.sessions, pid, native, repo, "idle")
	var id string
	eventually(t, "live session discovered", func() bool { id = c.d.SessionID("claude", native); return id != "" })
	c.d.rememberSessionProcess(protocol.StartedSession{ID: "launch_exited", SessionID: id, Harness: "claude", NativeID: native})
	seedClaudeSessionFile(t, c.sessions, pid, native, repo, "exited")
	eventually(t, "exited session reported offline", func() bool { a := c.agentOf(t, id); return a != nil && !a.Online && a.Status == "exited" })
	if c.d.sessionMarkerLive(id) {
		t.Fatal("exited session still protects its orphans")
	}
	eventually(t, "session end persisted", func() bool {
		var at int64
		err := c.d.st.db.QueryRow(`SELECT ended_at FROM cleanup_sessions WHERE marker='launch_exited'`).Scan(&at)
		return err == nil && at > 0
	})
}

func newDeadOpenCodeSweepFixture(t *testing.T) *sweepFixture {
	t.Helper()
	f := newSweepFixture(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + listener.Addr().String()
	listener.Close()
	f.proc.Command = "opencode --server " + base
	f.ops.args = func(int) []string { return []string{"opencode", "--server", base} }
	old := setProcessEnviron(func(int) []string { return []string{"AGENT_NET_SESSION=launch_dead"} })
	t.Cleanup(func() { setProcessEnviron(old) })
	alive := true
	f.ops.cwds = func([]int) map[int]string { return map[int]string{401: f.root} }
	f.ops.token = func(int) (string, bool) { return f.proc.Token, alive }
	f.ops.signal = func(_ int, sig syscall.Signal) error { f.signals = append(f.signals, sig); alive = false; return nil }

	return f
}

func TestSweepStopsMarkedDeadOpenCodeClients(t *testing.T) {
	f := newDeadOpenCodeSweepFixture(t)
	f.d.sweepOrphansWith(context.Background(), f.now, f.ops)
	if len(f.signals) != 0 {
		t.Fatal("stopped before an hour without a listener")
	}
	f.d.sweepOrphansWith(context.Background(), f.now.Add(orphanGrace+time.Second), f.ops)
	if !reflect.DeepEqual(f.signals, []syscall.Signal{syscall.SIGTERM}) {
		t.Fatalf("signals: %v, want TERM", f.signals)
	}
}

func TestSweepLeavesUnmarkedDeadOpenCodeClient(t *testing.T) {
	f := newDeadOpenCodeSweepFixture(t)
	f.ops.cwds = func([]int) map[int]string { return map[int]string{401: f.path} }
	old := setProcessEnviron(func(int) []string { return nil })
	t.Cleanup(func() { setProcessEnviron(old) })
	f.d.sweepOrphansWith(context.Background(), f.now, f.ops)
	f.d.sweepOrphansWith(context.Background(), f.now.Add(2*orphanGrace), f.ops)
	if len(f.signals) != 0 {
		t.Fatalf("unmarked client signalled: %v", f.signals)
	}
}

func TestSweepRestartsDeadClientGraceAfterListenerReturns(t *testing.T) {
	f := newDeadOpenCodeSweepFixture(t)
	f.d.sweepOrphansWith(context.Background(), f.now, f.ops)
	u, err := url.Parse(openCodeClientBase(f.ops.args(401)))
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", u.Host)
	if err != nil {
		t.Fatal(err)
	}
	f.d.sweepOrphansWith(context.Background(), f.now.Add(orphanGrace), f.ops)
	listener.Close()
	f.d.sweepOrphansWith(context.Background(), f.now.Add(2*orphanGrace), f.ops)
	if len(f.signals) != 0 {
		t.Fatalf("client signalled without a continuous dead hour: %v", f.signals)
	}
}
