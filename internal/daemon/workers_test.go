package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/usage"
	"golang.org/x/sys/unix"
)

func TestWorkerStartChecksTheTitle(t *testing.T) {
	good := protocol.WorkerStartRequest{Project: "shop", Task: "do it", Title: "Parser fix"}
	if _, err := checkedWorkerStart(good); err != nil {
		t.Fatalf("a short title: %v", err)
	}
	bad := good
	bad.Title = strings.Repeat("a", protocol.WorkerTitleMax+1)
	if _, err := checkedWorkerStart(bad); err == nil {
		t.Fatal("a title that is too long was accepted")
	}
	bad.Title = "first\nsecond"
	if _, err := checkedWorkerStart(bad); err == nil {
		t.Fatal("a title with a newline was accepted")
	}
}

// ---- helpers ----

type workerNode struct {
	*node
	cli  *localClient
	logs *logBuf
}

// fakeInventory is the harness list of a machine that has OpenCode, which the
// tests point at the test binary (the fake `opencode serve`).
func fakeInventory(context.Context) []protocol.HarnessInfo {
	return []protocol.HarnessInfo{{Name: "opencode", Path: os.Args[0], Version: "fake", Primary: true,
		Models: []string{"fake/m1", "fake/m2"}},
		{Name: "claude", Path: os.Args[0], Version: "fake"}, {Name: "pi", Path: os.Args[0], Version: "fake"},
		{Name: "codex", Path: os.Args[0], Version: "fake"}}
}

// startWorkerNode starts a node that can run workers. The settings are short.
// A start has no wall-clock deadline here (see startWorkerNodeSampled).
func startWorkerNode(t *testing.T, g *testGateway, set WorkerSettings, cfg func(*Config)) *workerNode {
	t.Helper()
	return startWorkerNodeSampled(t, g, set, cfg, true)
}

// startWorkerNodeWithDeadline is startWorkerNode with the start's wall-clock
// deadline (set.StartTimeout) on. Only a test whose start must end at that
// deadline uses it, such as one whose fake worker never registers: without the
// deadline that start would wait for good.
func startWorkerNodeWithDeadline(t *testing.T, g *testGateway, set WorkerSettings, cfg func(*Config)) *workerNode {
	t.Helper()
	return startWorkerNode(t, g, set, func(c *Config) {
		c.testNoStartDeadline = false
		if cfg != nil {
			cfg(c)
		}
	})
}

// startWorkerNodeSampled is startWorkerNode. Without a sampler the machine
// measures no CPU or memory, as a machine that runs none does.
func startWorkerNodeSampled(t *testing.T, g *testGateway, set WorkerSettings, cfg func(*Config), sampled bool) *workerNode {
	t.Helper()
	logs := &logBuf{}
	n := startNode(t, g, nodeOpts{exe: "/x/opencode", cmdline: "pi", detect: fakeInventory, interval: time.Hour,
		logger: log.New(logs, "", 0), cfg: func(c *Config) {
			c.Workers = set
			// A start has no wall-clock deadline unless the test asks for one
			// (startWorkerNodeWithDeadline): a loaded machine can pass a short
			// deadline before the fake harness is up, and the start then fails.
			c.testNoStartDeadline = true
			if len(set.OSSandbox) == 0 {
				// Fake harnesses run without the OS sandbox, which is on by
				// default. A test of the sandbox lists the project in
				// OSSandbox or sets OSSandboxOff back to nil in cfg.
				c.Workers.OSSandboxOff = []string{"*"}
			}
			if cfg != nil {
				cfg(c)
			}
			// Placement now waits for load reports, so fake worker machines
			// report a fixed load rather than reading the test host.
			if c.LoadProbe == nil {
				c.LoadProbe = roomyLoad
				if c.Workers.StartGap == 0 {
					c.Workers.StartGap = -1
				}
			}
			if sampled && c.UsageSampler == nil {
				reader := &procReader{}
				reader.tick(0)
				c.UsageSampler = usage.NewWith(reader, time.Hour, 5*time.Minute, nil)
			}
			if c.UsageReportInterval <= 0 {
				c.UsageReportInterval = 50 * time.Millisecond
			}
		}})
	t.Cleanup(func() { killAllWorkers(t, n.d) })
	w := &workerNode{node: n, cli: cliClient(t, n), logs: logs}
	eventually(t, "the gateway has the inventory and the owner session", func() bool {
		return inventoryOf(t, w.cli, n) && w.ownerID() != ""
	})
	if _, err := w.d.call(t.Context(), "node.usage", protocol.UsageReport{Workers: w.d.workerLoad()}); err != nil {
		t.Fatal(err)
	}
	return w
}

// killAllWorkers is the test cleanup: no worker outlives its test.
func killAllWorkers(t *testing.T, d *Daemon) {
	t.Helper()
	d.wmu.Lock()
	var children []*worker
	for _, w := range d.workers {
		children = append(children, w)
	}
	d.wmu.Unlock()
	for _, w := range children {
		d.wmu.Lock()
		pgid, exited := w.pgid, w.exited
		d.wmu.Unlock()
		if exited != nil {
			select {
			case <-exited:
				continue
			default:
			}
		}
		if pgid > 0 {
			syscall.Kill(-pgid, syscall.SIGKILL)
		}
		if exited != nil {
			select {
			case <-exited:
			case <-time.After(5 * time.Second):
				t.Errorf("worker process group %d did not exit", pgid)
			}
		}
	}
}

func inventoryOf(t *testing.T, cli *localClient, n *node) bool {
	// Callers poll this, so use a short answer budget: a slow gateway reply
	// under load is "not yet", and the next poll must still happen before the
	// caller's wait runs out.
	raw, err := cli.callWithin(scaled(2*time.Second), "nodes", nil)
	if err != nil {
		return false
	}
	var ni protocol.NodesInfo
	json.Unmarshal(raw, &ni)
	for _, v := range ni.Nodes {
		if v.NodeID == n.d.NodeID() && v.Online && v.Launch != nil && len(v.Harnesses) > 0 {
			return true
		}
	}
	return false
}

func (w *workerNode) ownerID() string {
	var info protocol.OperatorInfo
	json.Unmarshal(w.cli.mustCall("info", nil), &info)
	return info.OwnerSession
}

// newRepo makes a git repository named name and returns its resolved path.
func newRepo(t *testing.T, name string) string {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(base, name)
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# "+name+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "add", "README.md")
	gitIn(t, repo, "commit", "-q", "-m", "first")
	// The fake opencode writes its record into its folder; git ignores it.
	if err := os.WriteFile(filepath.Join(repo, ".git", "info", "exclude"), []byte("fake-opencode.json\nfake-claude.json\nfake-pi.json\nfake-codex.json\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return repo
}

func (w *workerNode) register(t *testing.T, repo string) {
	t.Helper()
	t.Cleanup(func() { w.d.Stop(); killAllWorkers(t, w.d) })
	var out protocol.ProjectAddOutcome
	json.Unmarshal(w.cli.mustCall("project_add", protocol.ProjectAddRequest{Paths: []string{repo}}), &out)
	if len(out.Added) != 1 {
		t.Fatalf("project not registered: %+v", out)
	}
}

// start asks for a worker that works in the project folder, unless the request
// names an isolation: most tests read what the fake harness wrote there. The
// default (a worktree in a repository) is tested with startDefault.
func (w *workerNode) start(req protocol.WorkerStartRequest) (protocol.WorkerStartResult, error) {
	if req.Isolation == "" {
		req.Isolation = protocol.IsolationNone
	}
	return w.startDefault(req)
}

// startDefault supplies a neutral area to legacy test cases.
func (w *workerNode) startDefault(req protocol.WorkerStartRequest) (protocol.WorkerStartResult, error) {
	raw, err := w.cli.call("worker_start", req)
	var res protocol.WorkerStartResult
	if err == nil {
		json.Unmarshal(raw, &res)
	}
	if err != nil || res.Status != "starting" {
		return res, err
	}
	// Most lifecycle tests need a fully launched worker. The start-deadline
	// tests exercise the immediate starting result directly.
	// Worktree starts run in the background and can take longer than the
	// 20 s this wait used to allow on a loaded machine. The wait ends as soon
	// as the task is sent, so a longer bound only costs failing tests time.
	deadline := time.Now().Add(scaled(60 * time.Second))
	for time.Now().Before(deadline) {
		for _, m := range w.messagesOf(w.t, w.ownerID()) {
			if m.To == res.SessionID && m.Type == protocol.TypeRequest {
				if wk := w.d.workerBySession(res.SessionID); wk != nil {
					w.d.wmu.Lock()
					done := wk.startDone
					w.d.wmu.Unlock()
					if done != nil {
						select {
						case <-done:
						default:
							continue
						}
					}
				}
				res.Task = &m
				res.Status = "started"
				return res, nil
			}
		}
		if w.d.workerBySession(res.SessionID) == nil {
			lines := w.logs.lines("worker.refused", "project="+res.Project)
			if len(lines) > 0 {
				return res, fmt.Errorf("%s", lines[len(lines)-1])
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	return res, fmt.Errorf("timed out waiting for worker %s to receive its task", res.SessionID)
}

func (w *workerNode) mustStart(t *testing.T, req protocol.WorkerStartRequest) protocol.WorkerStartResult {
	t.Helper()
	res, err := w.start(req)
	if err != nil {
		t.Fatalf("worker_start: %v\ndaemon log:\n%s", err, strings.Join(w.logs.lines(), "\n"))
	}
	if res.SessionID == "" {
		t.Fatalf("no session in %+v", res)
	}
	return res
}

func readFake(t *testing.T, dir string) fakeOCRecord {
	t.Helper()
	var rec fakeOCRecord
	eventually(t, "the fake opencode wrote its record", func() bool {
		raw, err := os.ReadFile(filepath.Join(dir, "fake-opencode.json"))
		return err == nil && json.Unmarshal(raw, &rec) == nil && rec.SessionID != ""
	})
	return rec
}

func alive(pid int) bool {
	_, ok := procToken(pid)
	return ok
}

func (w *workerNode) agents(t *testing.T, includeOwners bool) []protocol.AgentView {
	t.Helper()
	var r protocol.AgentsResult
	json.Unmarshal(w.cli.mustCall("list", protocol.QueryAgents{IncludeOwners: includeOwners}), &r)
	return r.Agents
}

func (w *workerNode) workers(t *testing.T) []protocol.WorkerView {
	t.Helper()
	var r protocol.WorkersResult
	json.Unmarshal(w.cli.mustCall("workers", nil), &r)
	return r.Workers
}

func (w *workerNode) messagesOf(t *testing.T, session string) []protocol.Message {
	t.Helper()
	var r struct {
		Messages []protocol.Message `json:"messages"`
	}
	json.Unmarshal(w.cli.mustCall("messages", protocol.QueryMessages{SessionID: session, Limit: 50}), &r)
	return r.Messages
}

// waitTask waits for the task the owner sends to a worker that started after
// the start was answered, and returns it. Its recipient is the worker.
func (w *workerNode) waitTask(t *testing.T, owner, text string) protocol.Message {
	t.Helper()
	var got protocol.Message
	eventually(t, "the worker task "+text, func() bool {
		for _, m := range w.messagesOf(t, owner) {
			if m.From == owner && m.Type == protocol.TypeRequest && strings.Contains(m.Body, text) {
				got = m
				return true
			}
		}
		return false
	})
	return got
}

// finishStarts waits until the daemon has sent everything its backgrounded
// starts send.
func finishStarts(t *testing.T, d *Daemon) {
	t.Helper()
	var done []chan struct{}
	eventually(t, "a backgrounded start", func() bool {
		d.wmu.Lock()
		defer d.wmu.Unlock()
		done = done[:0]
		for _, w := range d.workers {
			if w.startDone != nil {
				done = append(done, w.startDone)
			}
		}
		return len(done) > 0
	})
	for _, c := range done {
		select {
		case <-c:
		case <-time.After(scaled(20 * time.Second)):
			t.Fatal("a backgrounded start did not finish")
		}
	}
}

// replyTo waits for the reply to a message and returns it.
func (w *workerNode) replyTo(t *testing.T, session, parent string) protocol.Message {
	t.Helper()
	var got protocol.Message
	eventually(t, "a reply to "+parent, func() bool {
		for _, m := range w.messagesOf(t, session) {
			if m.ParentID == parent && m.Type == protocol.TypeReply {
				got = m
				return true
			}
		}
		return false
	})
	return got
}

func (w *workerNode) workerStopped(t *testing.T, g *testGateway, reason string) {
	t.Helper()
	eventually(t, "worker.stopped with reason "+reason, func() bool {
		evs, _ := g.gw.Store().Events("worker.stopped")
		for _, e := range evs {
			if strings.Contains(e, "reason="+reason) {
				return true
			}
		}
		return false
	})
}

// Fake workers need no production-length grace period before SIGKILL.
var shortSet = WorkerSettings{Tick: 25 * time.Millisecond, StartTimeout: scaled(8 * time.Second), MCPSettle: -1, KillGrace: 100 * time.Millisecond}

func TestShortWorkerSettingsBoundShutdown(t *testing.T) {
	if got := shortSet.filled().KillGrace; got > 500*time.Millisecond {
		t.Fatalf("test worker shutdown grace = %s, want at most 500ms", got)
	}
}

// ---- the lifecycle ----

// Start a worker from the command line (the owner), see its reply come back to
// the owner, send it a follow-up as the owner, and stop it. The process, its
// child and the whole group go away.
func TestWorkerLifecycleStartReplyStop(t *testing.T) {
	withFakeOpenCodeRouteSets(t, testWorkerLifecycleStartReplyStop)
}

func testWorkerLifecycleStartReplyStop(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	owner := w.ownerID()

	res := w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1", Task: "say ok"})
	if res.Project != "shop" || res.Path != repo || res.Harness != "opencode" || res.Model != "fake/m1" || res.Task == nil {
		t.Fatalf("result: %+v", res)
	}

	// How the process was started.
	rec := readFake(t, repo)
	if rec.Cwd != repo {
		t.Errorf("the worker runs in %s, not in the project %s", rec.Cwd, repo)
	}
	if len(rec.Args) != 5 || rec.Args[0] != "serve" || rec.Args[1] != "--hostname" || rec.Args[2] != "127.0.0.1" || rec.Args[3] != "--port" {
		t.Errorf("args: %v", rec.Args)
	}
	for _, a := range rec.Args {
		if strings.Contains(a, "auto") || strings.Contains(a, "dangerous") || strings.Contains(a, "yolo") {
			t.Errorf("a flag that turns permission checks off: %v", rec.Args)
		}
	}
	if !strings.HasPrefix(rec.Env["AGENT_NET_WORKER"], "w_") || rec.Env["AGENT_NET_SOCKET"] != w.cfg.SocketPath || rec.Env["OPENCODE_SERVER_PASSWORD"] == "" {
		t.Errorf("env: %v", rec.Env)
	}
	if !strings.HasPrefix(rec.Env["XDG_STATE_HOME"], filepath.Join(w.cfg.StateDir, "workers")) {
		t.Errorf("the worker shares the user's OpenCode state folder: %s", rec.Env["XDG_STATE_HOME"])
	}
	if rec.Env["XDG_DATA_HOME"] != filepath.Join(w.cfg.StateDir, "workers", rec.Env["AGENT_NET_WORKER"], "data") {
		t.Errorf("worker data folder: %q", rec.Env["XDG_DATA_HOME"])
	}
	if rec.LocationDir != url.QueryEscape(repo) {
		t.Errorf("the project was not loaded with its folder: %q", rec.LocationDir)
	}
	if rec.Pgid != rec.Pid {
		t.Errorf("the worker is not the leader of its own process group: pid %d pgid %d", rec.Pid, rec.Pgid)
	}
	if rec.Env["AGENT_NET_WORKER_SESSION_FILE"] != filepath.Join(w.cfg.StateDir, "workers", rec.Env["AGENT_NET_WORKER"], "session") {
		t.Errorf("session file: %q", rec.Env["AGENT_NET_WORKER_SESSION_FILE"])
	}
	model, _ := rec.SessionBody["model"].(map[string]any)
	if model["providerID"] != "fake" || model["id"] != "m1" {
		t.Errorf("session model: %v", rec.SessionBody)
	}
	if pw, _ := os.ReadFile(filepath.Join(w.cfg.StateDir, "daemon.db")); strings.Contains(string(pw), rec.Env["OPENCODE_SERVER_PASSWORD"]) {
		t.Error("the server password is stored in daemon.db")
	}
	passwordFile := filepath.Join(w.cfg.StateDir, "workers", rec.Env["AGENT_NET_WORKER"], "opencode-password")
	password, err := os.ReadFile(passwordFile)
	if err != nil || string(password) != rec.Env["OPENCODE_SERVER_PASSWORD"] {
		t.Fatalf("private password file: %v", err)
	}
	if info, err := os.Stat(passwordFile); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("private password file permissions: %v %v", info, err)
	}

	// The task is a normal message from the owner with the fixed preamble.
	if res.Task.WorkerTask == nil || !*res.Task.WorkerTask {
		t.Errorf("initial task missing marker: %+v", res.Task)
	}
	if res.Task.From != owner || res.Task.To != res.SessionID || res.Task.Type != protocol.TypeRequest {
		t.Errorf("task message: %+v", res.Task)
	}
	if !strings.HasPrefix(res.Task.Body, protocol.WorkerPreamble) || !strings.HasSuffix(res.Task.Body, "Task:\nsay ok") {
		t.Errorf("task body: %q", res.Task.Body)
	}

	// The reply goes back to the owner, and its body can be read here.
	reply := w.replyTo(t, owner, res.Task.ID)
	if reply.To != owner || reply.From != res.SessionID || !strings.HasPrefix(reply.Body, "ok from worker") {
		t.Fatalf("reply: %+v", reply)
	}
	var st protocol.MessageResult
	json.Unmarshal(w.cli.mustCall("message_status", protocol.QueryMessage{MessageID: reply.ID}), &st)
	if st.Message.Body != reply.Body {
		t.Errorf("the owner cannot read the reply body: %+v", st)
	}

	// The worker is a background session with an owner. The owner is not in
	// the plain agent list, but it is when asked for.
	var worker *protocol.AgentView
	for _, a := range w.agents(t, false) {
		a := a
		if protocol.IsOwner(a.Harness) {
			t.Errorf("the owner is listed as an agent: %+v", a)
		}
		if a.SessionID == res.SessionID {
			worker = &a
		}
	}
	if worker == nil || worker.Worker == nil || worker.Worker.Owner != owner || worker.Worker.Project != "shop" ||
		worker.Mode != protocol.ModeBackground || worker.Model == "" && false || !worker.Online {
		t.Fatalf("worker view: %+v", worker)
	}
	var ownerView *protocol.AgentView
	for _, a := range w.agents(t, true) {
		a := a
		if a.SessionID == owner {
			ownerView = &a
		}
	}
	if ownerView == nil || ownerView.Profile.Name != protocol.OwnerName(w.cfg.Hostname) || ownerView.Harness != protocol.OwnerHarness {
		t.Fatalf("owner view: %+v", ownerView)
	}
	ws := w.workers(t)
	if len(ws) != 1 || ws[0].SessionID != res.SessionID || ws[0].Owner != owner || ws[0].OwnerName != protocol.OwnerName(w.cfg.Hostname) ||
		ws[0].Project != "shop" || ws[0].Path != repo {
		t.Fatalf("workers: %+v", ws)
	}

	// A follow-up from the owner reaches the worker, which answers.
	var sent protocol.MessageSent
	json.Unmarshal(w.cli.mustCall("owner_send", protocol.OwnerSendRequest{To: res.SessionID, Body: "and run the tests"}), &sent)
	if sent.Message == nil || sent.Message.From != owner || sent.Message.To != res.SessionID {
		t.Fatalf("owner_send: %+v", sent)
	}
	if r := w.replyTo(t, owner, sent.Message.ID); !strings.HasPrefix(r.Body, "ok from worker") {
		t.Errorf("follow-up reply: %+v", r)
	}

	// Stop it: the group is gone, and an ended worker leaves the list.
	w.cli.mustCall("worker_stop", protocol.WorkerStopRequest{Session: res.SessionID})
	eventually(t, "the worker process is gone", func() bool { return !alive(rec.Pid) })
	eventually(t, "the child in the group is gone", func() bool { return !alive(rec.ChildPid) })
	if err := syscall.Kill(-rec.Pgid, 0); err != syscall.ESRCH {
		t.Errorf("the process group is still there: %v", err)
	}
	eventually(t, "the stopped worker leaves the list", func() bool { return len(w.workers(t)) == 0 })
	w.workerStopped(t, g, protocol.StopRequested)
	started, _ := g.gw.Store().Events("worker.started")
	if len(started) != 1 || !strings.Contains(started[0], "project=shop") || !strings.Contains(started[0], "owner="+owner) {
		t.Errorf("worker.started events: %v", started)
	}
	if n := len(g.logs.lines("event=worker.started", "session="+res.SessionID)); n != 1 {
		t.Errorf("gateway worker.started lines: %d", n)
	}
	if n := len(g.logs.lines("event=worker.stopped", "reason=stopped", "session="+res.SessionID)); n != 1 {
		t.Errorf("gateway worker.stopped lines: %d", n)
	}
	eventually(t, "the daemon logs the end", func() bool {
		return len(w.logs.lines("worker.stopped", "reason=stopped", "session="+res.SessionID)) == 1 &&
			len(w.logs.lines("worker.started", "session="+res.SessionID, "project=shop")) == 1
	})
	if w.d.workerCount() != 0 {
		t.Errorf("the daemon still counts %d workers", w.d.workerCount())
	}
	eventually(t, "the ended worker row is kept and reported", func() bool {
		rows, _ := w.d.st.workers()
		return len(rows) == 1 && rows[0].EndedReason == protocol.StopRequested && rows[0].Reported && !rows[0].Resumable
	})
	if rows, _ := w.d.st.workers(); len(rows) != 1 {
		t.Errorf("worker rows in daemon.db: %+v", rows)
	}
	if _, err := os.Stat(filepath.Join(w.cfg.StateDir, "workers")); err == nil {
		if ents, _ := os.ReadDir(filepath.Join(w.cfg.StateDir, "workers")); len(ents) != 0 {
			t.Errorf("the worker folder is not cleaned up: %v", ents)
		}
	}
}

// A running worker carries the context figure of its last step and its token
// total, refreshed on the tick, in the workers view that a TUI on another
// machine also reads.
func TestWorkerUsageReachesTheWorkersView(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, func(c *Config) {
		// The view reads the figures from the session report, and a report
		// that only moves them waits for the activity interval (30 s in
		// production). The first report can go out before the first stats
		// read has the figures, so send the next report at once, as the Pi
		// tests do.
		c.testPushActivityEvery = 50 * time.Millisecond
	})
	w.register(t, newRepo(t, "shop"))
	res := w.mustStart(t, protocol.WorkerStartRequest{Project: "shop", Harness: "opencode", Model: "fake/m1", Task: "say ok"})

	eventually(t, "the worker's context and tokens", func() bool {
		ws := w.workers(t)
		return len(ws) == 1 && ws[0].SessionID == res.SessionID &&
			ws[0].ContextTokens == 84000 && ws[0].ContextLimit == 1000000 && ws[0].Tokens == 1540
	})
	// The same figures are on the agent list, from which the gateway stores
	// them for a TUI on another machine.
	for _, a := range w.agents(t, false) {
		if a.SessionID == res.SessionID {
			if a.Worker == nil || a.Worker.ContextTokens != 84000 || a.Worker.ContextLimit != 1000000 || a.Worker.Tokens != 1540 {
				t.Fatalf("agent list worker: %+v", a.Worker)
			}
		}
	}
}

// A worker that ignores SIGTERM is killed anyway.
func TestWorkerStopKillsAProcessThatIgnoresTerm(t *testing.T) {
	t.Setenv("FAKE_OC_IGNORE_TERM", "1")
	g := startGateway(t, t.TempDir(), "")
	set := shortSet
	set.KillGrace = 300 * time.Millisecond
	// The fake server is a whole test binary. Under a large test set on a
	// loaded machine its start can exceed the short default, so give it the
	// same wider bound as the other harness tests. The start has no deadline of
	// its own here (startWorkerNode), but the owner's call waits for it at most
	// StartTimeout plus a minute (local.go).
	set.StartTimeout = scaled(30 * time.Second)
	w := startWorkerNode(t, g, set, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	res := w.mustStart(t, protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "x"})
	rec := readFake(t, repo)
	w.cli.mustCall("worker_stop", protocol.WorkerStopRequest{Session: res.SessionID})
	eventually(t, "killed", func() bool { return !alive(rec.Pid) && !alive(rec.ChildPid) })
}

// ---- the timers ----

func TestWorkerEndsWhenIdle(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	set := shortSet
	set.Idle = 400 * time.Millisecond
	w := startWorkerNode(t, g, set, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	w.mustStart(t, protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "x"})
	rec := readFake(t, repo)
	w.workerStopped(t, g, protocol.StopIdle)
	eventually(t, "the process is gone", func() bool { return !alive(rec.Pid) && !alive(rec.ChildPid) })
}

// A message to or from the worker restarts the idle time.
func TestWorkerMessagesKeepItAlive(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	set := shortSet
	// One send to the worker can take about a second under the race detector
	// on a busy machine. It keeps the worker alive while it is in flight (see
	// TestWorkerWithMessageInFlightIsNotIdle), and the limit stays well above
	// that. The talk below lasts longer than the limit, so a worker that
	// ignored the messages would still end during the talk.
	set.Idle = 2 * time.Second
	w := startWorkerNode(t, g, set, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	res := w.mustStart(t, protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "x"})
	// Keep talking for longer than the idle time. One send every 250ms or more
	// stays under the owner rate limit (protocol.RatePerMinute per session)
	// and leaves gaps far below the idle time.
	end := time.Now().Add(set.Idle + time.Second)
	for time.Now().Before(end) {
		w.cli.mustCall("owner_send", protocol.OwnerSendRequest{To: res.SessionID, Body: "ping"})
		time.Sleep(250 * time.Millisecond)
	}
	if evs, _ := g.gw.Store().Events("worker.stopped"); len(evs) != 0 {
		t.Fatalf("a worker that was talked to ended: %v", evs)
	}
	w.workerStopped(t, g, protocol.StopIdle) // then it goes quiet and ends
}

// A message that is still on its way through the gateway keeps the worker
// alive, even when the round trip takes longer than the idle limit. The send
// restarts the idle clock when it is handed to the gateway, so a worker with a
// message in flight must not be ended before that message lands.
func TestWorkerWithMessageInFlightIsNotIdle(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	set := shortSet
	set.Idle = 400 * time.Millisecond
	held := make(chan struct{}, 1)
	release := make(chan struct{})
	w := startWorkerNode(t, g, set, func(c *Config) {
		c.testGatewayCall = func(ctx context.Context, typ string, params any) (json.RawMessage, bool, error) {
			if p, ok := params.(protocol.MsgSend); typ == "msg.send" && ok && p.Body == "slow ping" {
				held <- struct{}{}
				<-release
			}
			return nil, false, nil
		}
	})
	repo := newRepo(t, "shop")
	w.register(t, repo)
	res := w.mustStart(t, protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "x"})
	sent := make(chan error, 1)
	go func() {
		_, err := w.cli.call("owner_send", protocol.OwnerSendRequest{To: res.SessionID, Body: "slow ping"})
		sent <- err
	}()
	select {
	case <-held:
	case <-time.After(scaled(10 * time.Second)):
		close(release)
		t.Fatal("the slow send did not start")
	}
	// Hold the send for longer than the idle limit. Before the message lands
	// the worker must not be ended: the owner is talking to it.
	time.Sleep(3 * set.Idle)
	work := w.d.workerBySession(res.SessionID)
	stopping := true
	if work != nil {
		w.d.wmu.Lock()
		stopping = work.stopping
		w.d.wmu.Unlock()
	}
	if work == nil || stopping {
		close(release)
		t.Fatalf("a worker with a message in flight was ended as idle (running=%v stopping=%v)", work != nil, stopping)
	}
	close(release)
	if err := <-sent; err != nil {
		t.Fatalf("owner_send with a message in flight: %v", err)
	}
	w.workerStopped(t, g, protocol.StopIdle) // then it goes quiet and ends
}

// A busy session is working, even when no message has come for the idle time.
func TestBusyWorkerIsNotIdle(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	// The idle limit never ends this worker by itself: the test expires the
	// idle clock by hand, after the harness state it needs is in place. A short
	// limit would race the harness status poll, which is slower under load.
	set := shortSet
	set.Idle = time.Hour
	// The fake server is a race-built test binary. On a loaded host its start
	// can take longer than the short default, so the start bound is wider. The
	// start has no deadline of its own here (startWorkerNode), but the owner's
	// call waits for it at most StartTimeout plus a minute (local.go).
	set.StartTimeout = scaled(30 * time.Second)
	w := startWorkerNode(t, g, set, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	res := w.mustStart(t, protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "x"})
	var native string
	eventually(t, "the worker's session and task", func() bool {
		rows, _ := w.d.st.workers()
		if len(rows) != 1 || rows[0].NativeID == "" || rows[0].TaskMsg == "" {
			return false
		}
		if rows[0].SessionID != res.SessionID {
			t.Fatalf("session %q, want %q", rows[0].SessionID, res.SessionID)
		}
		native = rows[0].NativeID
		return true
	})
	// Let the fake's first turn report idle before setting the next busy state.
	eventually(t, "the first turn is idle", func() bool {
		w.d.wmu.Lock()
		defer w.d.wmu.Unlock()
		for _, worker := range w.d.workers {
			if worker.sessionID == res.SessionID {
				return !worker.turnActive
			}
		}
		return false
	})
	// The harness says the session is busy: it is in the middle of a turn.
	w.d.wmu.Lock()
	var activeFile string
	for _, worker := range w.d.workers {
		if worker.sessionID == res.SessionID {
			activeFile = filepath.Join(worker.dir, "data", "fake-active")
		}
	}
	w.d.wmu.Unlock()
	if err := os.WriteFile(activeFile, []byte(native), 0600); err != nil {
		t.Fatal(err)
	}
	eventually(t, "OpenCode reports the busy turn", func() bool {
		ls := w.d.sessionByID(res.SessionID)
		return ls != nil && w.d.infoOf(ls).Status == "busy"
	})
	// The worker has had no message for longer than its idle limit, and it is
	// busy. A busy worker must stay running: the daemon restarts the idle clock
	// on each tick it sees the busy session.
	expireIdle := func() {
		w.d.wmu.Lock()
		defer w.d.wmu.Unlock()
		for _, worker := range w.d.workers {
			if worker.sessionID == res.SessionID {
				worker.lastActive = time.Now().Add(-2 * time.Hour)
			}
		}
	}
	expireIdle()
	busySince := time.Now()
	eventually(t, "busy worker stays running past its idle limit", func() bool {
		if n := w.d.workerCount(); n != 1 {
			t.Fatalf("a busy worker was ended as idle: %d running", n)
		}
		return time.Since(busySince) >= 900*time.Millisecond
	})
	// The harness goes idle. When it stays quiet, the idle limit applies again.
	// Activity that reaches the daemon after an expiry (a late message, for
	// example) restarts the clock, so the test expires it again on each poll.
	// A busy tick cannot end the worker, and once the turn is over the expired
	// clock ends it.
	if err := os.Remove(activeFile); err != nil {
		t.Fatal(err)
	}
	eventually(t, "idle worker ended by its idle limit", func() bool {
		expireIdle()
		return w.d.workerCount() == 0
	})
	w.workerStopped(t, g, protocol.StopIdle)
}

// Tokens that grow mean the worker is still working, so the idle limit does
// not end it.
func TestWorkerWithGrowingTokensIsNotIdle(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	set := shortSet
	set.Idle = 700 * time.Millisecond
	w := startPiNode(t, g, set)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	w.mustStart(t, protocol.WorkerStartRequest{Model: "openai/gpt-4.1-nano", Project: "shop", Harness: "pi", Task: "x", Isolation: protocol.IsolationWorktree})
	var file string
	eventually(t, "the worker's session and task", func() bool {
		rows, _ := w.d.st.workers()
		if len(rows) != 1 || rows[0].NativeID == "" || rows[0].TaskMsg == "" {
			return false
		}
		file = piSessionFile(w.cfg.PiSessionsDir, rows[0].NativeID)
		return file != ""
	})
	// The harness reports more work every so often, for longer than the idle
	// limit. Its session file grows as Pi writes usage.
	end := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(end) {
		if f, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
			f.WriteString(`{"type":"usage","usage":{"input":10,"output":10}}` + "\n")
			f.Close()
		}
		time.Sleep(100 * time.Millisecond)
	}
	if n := w.d.workerCount(); n != 1 {
		t.Fatalf("a worker whose tokens grow was ended as idle: %d running", n)
	}
	w.cli.mustCall("worker_stop", protocol.WorkerStopRequest{Session: w.workers(t)[0].SessionID})
}

func TestWorkerEndsAtMaxAge(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	set := shortSet
	set.MaxAge = time.Hour
	w := startWorkerNode(t, g, set, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	w.mustStart(t, protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "x"})
	ageWorkers(w, 2*time.Hour)
	w.workerStopped(t, g, protocol.StopMaxAge)
}

// ageWorkers moves the clock for the running workers after their task arrives.
func ageWorkers(w *workerNode, age time.Duration) {
	w.d.wmu.Lock()
	defer w.d.wmu.Unlock()
	for _, wk := range w.d.workers {
		wk.startedAt = wk.startedAt.Add(-age)
	}
}

// When the owner session ends and stays away longer than the grace time, its
// worker ends. A worker whose owner is back in time stays.
func TestWorkerEndsWhenItsOwnerIsGone(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	set := shortSet
	set.OwnerGrace = 500 * time.Millisecond
	w := startWorkerNode(t, g, set, func(c *Config) {
		c.Workers.Tick = 25 * time.Millisecond
		// Wait for launch before exercising the owner's disconnect.
		c.testStartBudget = shortSet.StartTimeout
	})
	repo := newRepo(t, "shop")
	w.register(t, repo)
	// The owner is an agent session (Pi) that starts the worker itself.
	pi, piID := helloPi(t, w.node, "owner-pi", "/work/pi", true)
	res := mustWorker(t, pi.mustCall("worker_start", protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "x", Isolation: protocol.IsolationNone}))
	if res.Task == nil || res.Task.From != piID {
		t.Fatalf("the task is not from the calling session: %+v", res.Task)
	}
	// The worker's reply comes to the agent session that started it.
	if m := pi.nextPush(); m.Type != protocol.TypeReply || m.From != res.SessionID || !strings.HasPrefix(m.Body, "ok from worker") {
		t.Fatalf("push to the caller: %+v", m)
	}
	rec := readFake(t, repo)
	pi.c.Close() // the owner session ends
	w.workerStopped(t, g, protocol.StopOwnerGone)
	eventually(t, "the process is gone", func() bool { return !alive(rec.Pid) })
}

func mustWorker(t *testing.T, raw json.RawMessage) protocol.WorkerStartResult {
	t.Helper()
	var res protocol.WorkerStartResult
	if err := json.Unmarshal(raw, &res); err != nil || res.SessionID == "" {
		t.Fatalf("bad result %s", raw)
	}
	return res
}

// ---- the limit, and who may start ----

func TestWorkerLimitPerMachine(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	set := shortSet
	set.Max = 2
	w := startWorkerNode(t, g, set, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	req := protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "x"}
	a := w.mustStart(t, req)
	w.mustStart(t, req)
	// At the hard cap a start is queued, not refused (decision 0018), and
	// nothing was started.
	third, err := w.start(req)
	if err != nil || third.Status != "queued" || third.QueueReason == "" {
		t.Fatalf("third worker: %+v %v", third, err)
	}
	if queued, _ := g.gw.Store().Events("worker.queued"); len(queued) != 1 || !strings.Contains(queued[0], "project=shop") {
		t.Errorf("worker.queued events: %v", queued)
	}
	if refused, _ := g.gw.Store().Events("worker.refused"); len(refused) != 0 {
		t.Errorf("worker.refused events: %v", refused)
	}
	if w.d.workerCount() != 2 {
		t.Errorf("workers %d", w.d.workerCount())
	}
	// Stopping one makes room: the queued start goes.
	w.cli.mustCall("worker_stop", protocol.WorkerStopRequest{Session: a.SessionID})
	eventually(t, "the queued third starts", func() bool {
		events, _ := g.gw.Store().Events("worker.started")
		return len(events) == 3 && w.d.workerCount() == 2
	})
}

// A worker cannot start workers: the daemon checks the worker flag of the
// calling session, whatever the model says.
func TestWorkerCannotStartWorkers(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	shop := newRepo(t, "shop")
	w.register(t, shop)
	res := w.mustStart(t, protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "x"})
	w.replyTo(t, w.ownerID(), res.Task.ID)
	// The worker (the fake plugin) asks for another worker.
	var sent protocol.MessageSent
	json.Unmarshal(w.cli.mustCall("owner_send", protocol.OwnerSendRequest{To: res.SessionID, Body: "FAKE:start"}), &sent)
	r := w.replyTo(t, w.ownerID(), sent.Message.ID)
	if !strings.Contains(r.Body, "a worker cannot start workers") {
		t.Fatalf("the worker was able to ask: %q", r.Body)
	}
	if w.d.workerCount() != 1 {
		t.Fatalf("a worker started a worker: %d workers", w.d.workerCount())
	}
	if len(w.logs.lines("worker.refused", "a worker cannot start workers")) != 1 {
		t.Errorf("no worker.refused line: %v", w.logs.lines("worker.refused"))
	}
	// The gateway refuses it too, if a daemon let it through.
	wk := w.workerSession(t, res.SessionID)
	_, err := w.d.call(context.Background(), "worker.start", protocol.WorkerStartFrame{
		WorkerStartRequest: protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "x"}, Owner: wk})
	if err == nil || !strings.Contains(err.Error(), "a worker cannot start workers") {
		t.Fatalf("the gateway let a worker start a worker: %v", err)
	}
	_, err = w.d.call(context.Background(), "worker.profile.list", protocol.WorkerProfileFrame{Requester: wk})
	if err == nil || !strings.Contains(err.Error(), "non-worker session") {
		t.Fatalf("worker could read profiles: %v", err)
	}
}

func (w *workerNode) workerSession(t *testing.T, id string) string {
	t.Helper()
	if wk := w.d.workerBySession(id); wk == nil {
		t.Fatal("no such worker")
	}
	return id
}

// A start from the command line that comes from inside an agent (its shell
// tool) is refused: the process is a descendant of an agent session.
func TestOwnerActionsRefuseACallerInsideAnAgent(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	fa := &fakeAdapter{harness: "fake"}
	n := startNode(t, g, nodeOpts{adapter: fa, realGate: true})
	// The fake agent's process is the parent of this test process, as if the
	// test were the shell tool of that agent.
	fa.setSessions(protocol.SessionInfo{Harness: "fake", NativeID: "na", PID: os.Getppid(), Cwd: "/work/a", Name: "alice",
		Status: "idle", Delivery: "native-claude"})
	cli := cliClient(t, n)
	eventually(t, "owner session", func() bool {
		var info protocol.OperatorInfo
		json.Unmarshal(cli.mustCall("info", nil), &info)
		return info.OwnerSession != ""
	})
	for _, c := range []struct {
		method string
		params any
	}{
		{"owner_send", protocol.OwnerSendRequest{To: "s_x", Body: "hi"}},
		{"worker_start", protocol.WorkerStartRequest{Model: "fake/m1", Project: "p", Harness: "opencode", Task: "t"}},
		{"worker_stop", protocol.WorkerStopRequest{Session: "s_x"}},
	} {
		_, err := cli.call(c.method, c.params)
		if err == nil || !strings.Contains(err.Error(), "inside an agent session") {
			t.Errorf("%s from inside an agent: %v", c.method, err)
		}
	}
	// The reads still work from there.
	if _, err := cli.call("list", nil); err != nil {
		t.Errorf("list: %v", err)
	}
}

// ---- who may connect as a worker's session ----

func TestOnlyTheWorkersProcessCanConnectAsItsSession(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	w.mustStart(t, protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "x"})
	rec := readFake(t, repo)
	// The user's own OpenCode service sees the session in the shared database
	// and tries to register it: refused.
	lc := dialLocal(t, w.sock)
	_, err := lc.call("hello", map[string]any{"client": "opencode", "harness": "opencode", "native_id": rec.SessionID, "cwd": repo})
	if err == nil || !strings.Contains(err.Error(), "belongs to a worker") {
		t.Fatalf("a foreign process connected as the worker's session: %v", err)
	}
	// An unrelated session of another id is not affected.
	lc2 := dialLocal(t, w.sock)
	if _, err := lc2.call("hello", map[string]any{"client": "opencode", "harness": "opencode", "native_id": "ses_user", "cwd": "/work/u"}); err != nil {
		t.Fatalf("a normal OpenCode session was refused: %v", err)
	}
}

func TestPluginHelloRefusesSessionsInTheWorktreesFolder(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	wt := filepath.Join(w.cfg.StateDir, "worktrees")
	for _, harness := range []string{"opencode", "pi"} {
		// A stale worker session (its record and directory are gone) seen by the
		// user's own service: refused.
		for i, cwd := range []string{filepath.Join(wt, "w_gone"), wt + "/w_gone/sub/../sub", wt + "/"} {
			lc := dialLocal(t, w.sock)
			_, err := lc.call("hello", map[string]any{"client": harness, "harness": harness, "native_id": fmt.Sprintf("ses_old_%s_%d", harness, i), "cwd": cwd})
			if err == nil || !strings.Contains(err.Error(), "belongs to an agent-net worker") {
				t.Fatalf("%s: a session in the worktrees folder (%s) was accepted: %v", harness, cwd, err)
			}
		}
		// A sibling folder with the same prefix, and a normal folder, are fine.
		for i, cwd := range []string{wt + "-other/w_x", "/work/u"} {
			lc := dialLocal(t, w.sock)
			if _, err := lc.call("hello", map[string]any{"client": harness, "harness": harness, "native_id": fmt.Sprintf("ses_ok_%s_%d", harness, i), "cwd": cwd}); err != nil {
				t.Fatalf("%s: a normal session in %s was refused: %v", harness, cwd, err)
			}
		}
	}
}

func TestDropWorktreeSessionsClosesGhosts(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	lc := dialLocal(t, w.sock)
	if _, err := lc.call("hello", map[string]any{"client": "opencode", "harness": "opencode", "native_id": "ses_ghost", "cwd": "/work/u"}); err != nil {
		t.Fatal(err)
	}
	lc2 := dialLocal(t, w.sock)
	if _, err := lc2.call("hello", map[string]any{"client": "opencode", "harness": "opencode", "native_id": "ses_user", "cwd": "/work/v"}); err != nil {
		t.Fatal(err)
	}
	// A ghost registered by an older daemon: its cwd is in the worktrees folder.
	w.d.mu.Lock()
	w.d.sessions[key("opencode", "ses_ghost")].info.Cwd = filepath.Join(w.cfg.StateDir, "worktrees", "w_old")
	w.d.mu.Unlock()
	w.d.dropWorktreeSessions()
	eventually(t, "the ghost goes offline", func() bool {
		w.d.mu.Lock()
		defer w.d.mu.Unlock()
		return w.d.sessions[key("opencode", "ses_ghost")] == nil
	})
	w.d.mu.Lock()
	user := w.d.sessions[key("opencode", "ses_user")]
	w.d.mu.Unlock()
	if user == nil {
		t.Fatal("a normal session was dropped")
	}
}

// ---- start failures ----

func TestWorkerStartFailures(t *testing.T) {
	cases := []struct {
		name string
		env  string
		want string
		// hint is the setup advice the start error keeps when the plugin never
		// loaded, so the owner knows what to run. Other failures do not get it.
		hint string
	}{
		{"the plugin is not installed", "FAKE_OC_NOPLUGIN", "agent-net plugin did not load in the worker", "agent-net setup"},
		{"opencode exits at once", "FAKE_OC_EXIT", "exited at start", ""},
		{"the plugin registers another session", "FAKE_OC_WRONG_SESSION", "register", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// The fake auth commands are separate race-instrumented processes.
			t.Setenv("GORACE", "atexit_sleep_ms=0")
			t.Setenv(c.env, "1")
			g := startGateway(t, t.TempDir(), "")
			set := shortSet
			// Let the fake server bind before testing a missing plugin.
			set.StartTimeout = scaled(3 * time.Second)
			w := startWorkerNodeWithDeadline(t, g, set, nil)
			repo := newRepo(t, "shop")
			w.register(t, repo)
			_, err := w.start(protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "x"})
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("error %v, want %q", err, c.want)
			}
			if c.hint != "" && !strings.Contains(err.Error(), c.hint) {
				t.Errorf("error %v, want the setup hint %q", err, c.hint)
			}
			// Nothing is left running or stored.
			if w.d.workerCount() != 0 {
				t.Errorf("%d workers left", w.d.workerCount())
			}
			if rec, err := os.ReadFile(filepath.Join(repo, "fake-opencode.json")); err == nil {
				var r fakeOCRecord
				json.Unmarshal(rec, &r)
				eventually(t, "the failed worker is killed", func() bool { return !alive(r.Pid) && !alive(r.ChildPid) })
			}
			if len(w.logs.lines("worker.refused", "project=shop")) == 0 {
				t.Error("no worker.refused line")
			}
		})
	}
}

// ---- refusals at the gateway ----

func TestWorkerRefusals(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	shop := newRepo(t, "shop")
	w.register(t, shop)
	// A machine that refuses workers, with the same project name.
	g2 := w // the second machine joins the same gateway
	other := startWorkerNode(t, g, shortSet, func(c *Config) { c.NoLaunch = true })
	otherRepo := newRepo(t, "private")
	other.register(t, otherRepo)
	// A machine with no OpenCode.
	bare := startNode(t, g, nodeOpts{exe: "/x/opencode", interval: time.Hour,
		detect: func(context.Context) []protocol.HarnessInfo { return []protocol.HarnessInfo{} }})
	bareCLI := cliClient(t, bare)
	bareRepo := newRepo(t, "bare")
	json.Unmarshal(bareCLI.mustCall("project_add", protocol.ProjectAddRequest{Paths: []string{bareRepo}}), &protocol.ProjectAddOutcome{})
	_ = g2

	cases := []struct {
		name string
		req  protocol.WorkerStartRequest
		want string
	}{
		{"unknown project", protocol.WorkerStartRequest{Model: "fake/m1", Project: "nope", Harness: "opencode", Task: "x"}, `no project named "nope" is known`},
		{"harness the machine has not", protocol.WorkerStartRequest{Model: "fake/m1", Project: "bare", Harness: "opencode", Task: "x"}, "opencode is not installed on"},
		{"unsupported harness", protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "gemini", Task: "x"}, "workers can run these harnesses: opencode, claude, pi, codex"},
		{"machine that refuses workers", protocol.WorkerStartRequest{Model: "fake/m1", Project: "private", Harness: "opencode", Task: "x"}, "does not accept workers (it was set up with --no-launch)"},
		{"wrong machine named", protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Machine: "elsewhere", Harness: "opencode", Task: "x"}, `no project named "shop" on machine "elsewhere"`},
		{"no brief", protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode"}, "problem is required"},
	}
	for _, c := range cases {
		_, err := w.start(c.req)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error %v, want %q", c.name, err, c.want)
		}
	}
	// The gateway recorded its refusals, with the reason.
	refused, _ := g.gw.Store().Events("worker.refused")
	if len(refused) != len(cases)-1 { // "no brief" is refused before it reaches the gateway
		t.Errorf("worker.refused events: %d %v", len(refused), refused)
	}
	if nodes := inventoryNodes(t, w.cli); nodes != 3 {
		t.Errorf("nodes: %d", nodes)
	}
	if v := launchOf(t, w.cli, other.d.NodeID()); v == nil || *v {
		t.Errorf("the --no-launch machine reports %v", v)
	}
	if v := launchOf(t, w.cli, w.d.NodeID()); v == nil || !*v {
		t.Errorf("the default machine reports %v", v)
	}
	nothing, _ := os.ReadFile(filepath.Join(shop, "fake-opencode.json"))
	if len(nothing) != 0 {
		t.Error("a worker was started although every start was refused")
	}
}

func inventoryNodes(t *testing.T, cli *localClient) int {
	var ni protocol.NodesInfo
	json.Unmarshal(cli.mustCall("nodes", nil), &ni)
	return len(ni.Nodes)
}

func launchOf(t *testing.T, cli *localClient, node string) *bool {
	var ni protocol.NodesInfo
	json.Unmarshal(cli.mustCall("nodes", nil), &ni)
	for _, n := range ni.Nodes {
		if n.NodeID == node {
			return n.Launch
		}
	}
	return nil
}

// A project on two machines chooses automatically; an explicit machine still wins.
func TestWorkerProjectOnTwoMachines(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	a := startWorkerNode(t, g, shortSet, nil)
	b := startWorkerNode(t, g, shortSet, nil)
	ra, rb := newRepo(t, "shop"), newRepo(t, "shop")
	a.register(t, ra)
	b.register(t, rb)
	req := protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "x"}
	automatic := a.mustStart(t, req)
	if automatic.NodeID != a.d.NodeID() && automatic.NodeID != b.d.NodeID() {
		t.Fatalf("automatic machine: %+v", automatic)
	}
	a.cli.mustCall("worker_stop", protocol.WorkerStopRequest{Session: automatic.SessionID})
	eventually(t, "automatic worker stopped", func() bool { return a.d.workerCount() == 0 && b.d.workerCount() == 0 })
	// Named, it runs on the other machine; the reply still comes back here.
	req.Machine = b.cfg.Hostname
	res := a.mustStart(t, req)
	if res.NodeID != b.d.NodeID() || res.Path != rb {
		t.Fatalf("started on the wrong machine: %+v", res)
	}
	rec := readFake(t, rb)
	if rec.Cwd != rb || b.d.workerCount() != 1 || a.d.workerCount() != 0 {
		t.Errorf("the process must run on the project's machine only: %+v %d %d", rec, b.d.workerCount(), a.d.workerCount())
	}
	reply := a.replyTo(t, a.ownerID(), res.Task.ID)
	if reply.To != a.ownerID() {
		t.Errorf("reply: %+v", reply)
	}
	// The worker is listed with its owner on the other machine, and the person
	// at the first machine can stop it.
	ws := a.workers(t)
	if len(ws) != 1 || ws[0].Owner != a.ownerID() || ws[0].OwnerName != protocol.OwnerName(a.cfg.Hostname) || ws[0].Hostname != b.cfg.Hostname {
		t.Fatalf("workers: %+v", ws)
	}
	a.cli.mustCall("worker_stop", protocol.WorkerStopRequest{Session: res.SessionID})
	eventually(t, "stopped on the other machine", func() bool { return b.d.workerCount() == 0 && !alive(rec.Pid) })
}

// An agent may stop its own workers, and only those.
func TestAgentStopsOnlyItsOwnWorkers(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	mine, mineID := helloPi(t, w.node, "pi-a", "/work/a", true)
	other, _ := helloPi(t, w.node, "pi-b", "/work/b", true)
	res := mustWorker(t, mine.mustCall("worker_start", protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "x"}))
	if res.Status == "starting" {
		eventually(t, "the worker receives its task", func() bool {
			for _, m := range w.messagesOf(t, mineID) {
				if m.To == res.SessionID && m.Type == protocol.TypeRequest {
					return true
				}
			}
			return false
		})
	}
	if _, err := other.call("worker_stop", protocol.WorkerStopRequest{Session: res.SessionID}); err == nil ||
		!strings.Contains(err.Error(), "only the worker's owner") {
		t.Fatalf("another agent stopped the worker: %v", err)
	}
	if w.d.workerCount() != 1 {
		t.Fatal("the worker is gone")
	}
	mine.mustCall("worker_stop", protocol.WorkerStopRequest{Session: res.SessionID})
	eventually(t, "stopped by its owner", func() bool { return w.d.workerCount() == 0 })
}

// ---- the owner as a sender ----

func TestOwnerSendsAsTheUserInPerson(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "pi"})
	cli := cliClient(t, n)
	pi, piID := helloPi(t, n, "pi-1", "/work/p", true)
	var info protocol.OperatorInfo
	eventually(t, "owner session", func() bool {
		json.Unmarshal(cli.mustCall("info", nil), &info)
		return info.OwnerSession != ""
	})

	var sent protocol.MessageSent
	json.Unmarshal(cli.mustCall("owner_send", protocol.OwnerSendRequest{To: piID, Body: "please stop and summarise"}), &sent)
	if sent.Message == nil || sent.Message.From != info.OwnerSession {
		t.Fatalf("sent: %+v", sent)
	}
	push := pi.nextPush()
	if push.FromHarness != protocol.OwnerHarness || push.FromName != protocol.OwnerName(n.cfg.Hostname) || push.Body != "please stop and summarise" {
		t.Fatalf("the plugin must be told this is the owner: %+v", push)
	}
	// The agent answers with a reply: it goes to the owner, who can read it.
	rep := sendResult(t, pi.mustCall("reply", map[string]any{"message_id": push.ID, "body": "summary: done"}))
	if rep.To != info.OwnerSession {
		t.Fatalf("the reply did not go to the owner: %+v", rep)
	}
	eventually(t, "reply delivered to the owner session", func() bool {
		return messageState(t, cli, rep.ID) == protocol.StateDelivered
	})
	var got protocol.MessageResult
	json.Unmarshal(cli.mustCall("message_status", protocol.QueryMessage{MessageID: rep.ID}), &got)
	if got.Message.Body != "summary: done" || got.Message.FromHarness != "pi" {
		t.Fatalf("owner cannot read the reply: %+v", got)
	}
	// The sender is never a parameter: an extra sender field is ignored.
	var sent2 protocol.MessageSent
	json.Unmarshal(cli.mustCall("owner_send", map[string]any{"to": piID, "body": "again", "sender_session_id": piID}), &sent2)
	if sent2.Message == nil || sent2.Message.From != info.OwnerSession {
		t.Fatalf("a sender in the params was used: %+v", sent2)
	}
}

// An agent connection cannot send as the owner, with any method.
func TestAgentsCannotSendAsTheOwner(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "pi"})
	cli := cliClient(t, n)
	pi, piID := helloPi(t, n, "pi-1", "/work/p", true)
	other, otherID := helloPi(t, n, "pi-2", "/work/q", true)
	_ = other
	var info protocol.OperatorInfo
	eventually(t, "owner session", func() bool {
		json.Unmarshal(cli.mustCall("info", nil), &info)
		return info.OwnerSession != ""
	})
	if _, err := pi.call("owner_send", protocol.OwnerSendRequest{To: otherID, Body: "x"}); err == nil ||
		!strings.Contains(err.Error(), "only the owner") {
		t.Fatalf("an agent used owner_send: %v", err)
	}
	// The normal send uses the bound session whatever the params say.
	m := sendResult(t, pi.mustCall("send", map[string]any{"to": otherID, "body": "x", "sender_session_id": info.OwnerSession, "from": info.OwnerSession}))
	if m.From != piID {
		t.Fatalf("an agent sent as someone else: %+v", m)
	}
	// And it cannot register an owner session of its own.
	if _, err := pi.call("hello", map[string]any{"client": "owner", "harness": "owner", "native_id": "owner"}); err == nil {
		t.Fatal("hello as owner was accepted")
	}
	lc := dialLocal(t, n.sock)
	if _, err := lc.call("hello", map[string]any{"client": "owner", "harness": "owner", "native_id": "owner"}); err == nil {
		t.Fatal("a connection can say hello as the owner")
	}
}

// ---- after a restart of the daemon ----

// The daemon takes its workers back after a restart, and cleans up after the
// ones that died while it was down.
func TestWorkersSurviveADaemonRestart(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	shop, other := newRepo(t, "shop"), newRepo(t, "other")
	w.register(t, shop)
	w.register(t, other)
	live := w.mustStart(t, protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "x"})
	dying := w.mustStart(t, protocol.WorkerStartRequest{Model: "fake/m1", Project: "other", Harness: "opencode", Task: "x"})
	recLive, recDying := readFake(t, shop), readFake(t, other)
	owner := w.ownerID()

	// Stop the daemon; one worker is killed while it is down.
	w.d.Stop()
	syscall.Kill(-recDying.Pgid, syscall.SIGKILL)
	eventually(t, "the second worker died", func() bool { return !alive(recDying.Pid) })
	if !alive(recLive.Pid) {
		t.Fatal("stopping the daemon killed a worker")
	}
	// A worker has its own session: nothing that signals the daemon's session
	// or process group (a service manager, a terminal) reaches it.
	if sid, err := unix.Getsid(recLive.Pid); err != nil || sid != recLive.Pid {
		t.Errorf("worker session %d (err %v), want its own (%d)", sid, err, recLive.Pid)
	}
	w.node.restart()
	w.cli = cliClient(t, w.node)

	// The live worker is adopted and its plugin reconnects.
	if w.d.workerCount() != 1 {
		t.Fatalf("adopted %d workers", w.d.workerCount())
	}
	eventually(t, "the adopted worker is online again with its worker flag", func() bool {
		for _, v := range w.workers(t) {
			if v.SessionID == live.SessionID && v.Online && v.Owner == owner {
				return true
			}
		}
		return false
	})
	// It still answers, and the other one is reported as lost.
	// Without the gateway link the send is only queued in the outbox.
	eventually(t, "the restarted daemon is linked to the gateway", w.d.Connected)
	var sent protocol.MessageSent
	json.Unmarshal(w.cli.mustCall("owner_send", protocol.OwnerSendRequest{To: live.SessionID, Body: "still there?"}), &sent)
	if sent.Message == nil && sent.Queued {
		// Connected does not mean the outbox has drained. A lost-worker
		// notice may still be queued, so this send can be queued behind it.
		eventually(t, "the queued message is delivered", func() bool {
			for _, m := range w.messagesOf(t, live.SessionID) {
				if m.From == owner && m.Body == "still there?" {
					sent.Message = &m
					return true
				}
			}
			return false
		})
	}
	if sent.Message == nil {
		t.Fatalf("owner_send did not deliver: %+v", sent)
	}
	w.replyTo(t, w.ownerID(), sent.Message.ID)
	w.workerStopped(t, g, protocol.StopLost)
	if evs, _ := g.gw.Store().Events("worker.stopped"); len(evs) != 1 || !strings.Contains(evs[0], "reason=lost") {
		t.Errorf("worker.stopped events: %v", evs)
	}
	// A worker lost at a restart is not the model's fault, even though the
	// owner's notice says failed: the track record counts it as infra.
	if tr, ok, err := g.gw.Store().TrackRecord(w.d.NodeID(), "opencode", "fake/m1", protocol.TrackRecordDays*24*time.Hour); err != nil ||
		!ok || tr.Infra != 1 || tr.Failed != 0 {
		t.Errorf("a lost run was counted against the model: %+v %v %v", tr, ok, err)
	}
	// The owner is told, with the status failed.
	n := w.waitNotice(t, 1)[0]
	if n.From != dying.SessionID || !strings.Contains(n.Body, "status: lost after daemon restart") || !strings.Contains(n.Body, "lost while the daemon was not running") {
		t.Errorf("lost notice: %+v", n)
	}
	// The adopted worker can be stopped like any other: the process is the
	// same one, found again by its process ID and start time.
	w.cli.mustCall("worker_stop", protocol.WorkerStopRequest{Session: live.SessionID})
	eventually(t, "the adopted worker is gone", func() bool { return !alive(recLive.Pid) && !alive(recLive.ChildPid) })
	eventually(t, "the adopted worker row is ended and reported", func() bool {
		rows, _ := w.d.st.workers()
		for _, r := range rows {
			if r.EndedReason == protocol.StopRequested && r.Reported {
				return true
			}
		}
		return false
	})
}

// The gateway link and the worker loop both report the workers that ended
// while the daemon was down. They can run at the same time, and a lost worker
// must be told to the gateway once.
func TestLostWorkerIsReportedOnceByConcurrentReporters(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	// The first gateway report waits here until the test lets it go. A
	// reporter that started earlier (the link connect or the worker loop) can
	// be in this state: it holds the claim while its call is in flight.
	held, release := make(chan struct{}), make(chan struct{})
	letGo := sync.OnceFunc(func() { close(release) })
	var sent atomic.Int32
	w := startWorkerNode(t, g, shortSet, func(c *Config) {
		c.testGatewayCall = func(_ context.Context, typ string, _ any) (json.RawMessage, bool, error) {
			if typ == "worker.stopped" && sent.Add(1) == 1 {
				close(held)
				<-release
			}
			return nil, false, nil
		}
	})
	// Registered after the node's cleanup, so it runs first and the held call
	// returns before the daemon stops.
	t.Cleanup(letGo)
	// A session the lost worker had, and a row for the worker that died while
	// the daemon was not running. Its process is gone: PID 1 is not it.
	_, sid := helloPi(t, w.node, "pi-lost", "/work/lost", true)
	row := workerRow{ID: "w_lost", Harness: "pi", Project: "shop", Path: "/x", Owner: w.ownerID(),
		NativeID: "pi-lost", SessionID: sid, PID: 1, PGID: 1, StartToken: "not-this-run",
		StartedAt: time.Now(), LastActive: time.Now(), EndedReason: protocol.StopLost}
	if err := w.d.st.saveWorker(row); err != nil {
		t.Fatal(err)
	}

	go w.d.reportWorkerEnds(context.Background())
	select {
	case <-held:
	case <-time.After(scaled(20 * time.Second)):
		t.Fatal("the first report never reached the gateway")
	}

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			w.d.reportWorkerEnds(context.Background())
		}()
	}
	close(start)
	wg.Wait()
	// The racers found the claim taken: none of them made a call.
	if n := sent.Load(); n != 1 {
		t.Fatalf("worker.stopped calls while the first report is held: %d", n)
	}

	// The reporters returning does not mean the report landed: the held call
	// finishes on its own time. Wait for the gateway to record it.
	letGo()
	eventually(t, "the lost worker is reported", func() bool {
		evs, _ := g.gw.Store().Events("worker.stopped")
		return len(evs) > 0
	})
	if evs, _ := g.gw.Store().Events("worker.stopped"); len(evs) != 1 || !strings.Contains(evs[0], "reason=lost") {
		t.Fatalf("worker.stopped events: %v", evs)
	}
	// A reporter that runs after the report finds the worker reported.
	w.d.reportWorkerEnds(context.Background())
	if n := sent.Load(); n != 1 {
		t.Fatalf("worker.stopped calls after the report landed: %d", n)
	}
}

// A lost worker whose WIP save keeps failing tells its caller once: the
// worker.stopped report may be retried, but its notice must not be resent.
func TestLostWorkerNoticeIsSentOnceWhenWIPSaveKeepsFailing(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	_, sid := helloPi(t, w.node, "pi-lost", "/work/lost", true)
	// The worker's own worktree, inside the folder this daemon creates.
	dir := filepath.Join(w.d.worktreesDir(), "w_lost")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, dir, "init", "-q", "-b", "worker")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, dir, "add", "README.md")
	gitIn(t, dir, "commit", "-q", "-m", "base")
	if err := os.WriteFile(filepath.Join(dir, "change.txt"), []byte("work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A fresh empty lock makes every WIP save fail, as the live case did.
	if err := os.WriteFile(filepath.Join(dir, ".git", "index.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	row := workerRow{ID: "w_lost", Harness: "pi", Project: "shop", Path: "/x", Owner: w.ownerID(),
		NativeID: "pi-lost", SessionID: sid, PID: 1, PGID: 1, StartToken: "not-this-run",
		StartedAt: time.Now(), LastActive: time.Now(), EndedReason: protocol.StopLost,
		Worktree: dir, Branch: "worker"}
	if err := w.d.st.saveWorker(row); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 4; i++ {
		w.d.reportWorkerEnds(context.Background())
		// The gateway report did not land: the row stays unreported and the
		// next cycle reaches lostNotice again, as after a dropped link.
		if _, err := w.d.st.db.Exec(`UPDATE workers SET reported = 0 WHERE id = ?`, row.ID); err != nil {
			t.Fatal(err)
		}
		w.d.releaseWorkerReport(row.ID)
	}

	got := w.notices(t)
	if len(got) != 1 {
		t.Fatalf("the lost worker sent %d notices, want 1", len(got))
	}
	if !strings.Contains(got[0].Body, "status: lost after daemon restart") || !strings.Contains(got[0].Body, "WIP commit failed") {
		t.Fatalf("lost notice: %+v", got[0])
	}
	if saved := w.wipSaved(t); len(saved) != 0 {
		t.Fatalf("a failed WIP save was reported as saved: %v", saved)
	}

	// The lock disappears. A later retry saves the WIP and sends one short
	// follow-up, and the lost notice is not repeated.
	if err := os.Remove(filepath.Join(dir, ".git", "index.lock")); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		w.d.reportWorkerEnds(context.Background())
		if _, err := w.d.st.db.Exec(`UPDATE workers SET reported = 0 WHERE id = ?`, row.ID); err != nil {
			t.Fatal(err)
		}
		w.d.releaseWorkerReport(row.ID)
	}
	if got := w.notices(t); len(got) != 1 {
		t.Fatalf("a retry repeated the lost notice: %d notices", len(got))
	}
	sha := gitOutT(t, dir, "rev-parse", "--short", "HEAD")
	if saved := w.wipSaved(t); len(saved) != 1 || !strings.Contains(saved[0].Body, "WIP saved as "+sha) {
		t.Fatalf("WIP saved follow-up: %v, want one with %s", saved, sha)
	}
}

// wipSaved returns the short WIP-saved follow-ups the owner received.
func (w *workerNode) wipSaved(t *testing.T) []protocol.Message {
	t.Helper()
	var out []protocol.Message
	for _, m := range w.messagesOf(t, w.ownerID()) {
		if strings.HasPrefix(m.Body, "WIP saved as ") {
			out = append(out, m)
		}
	}
	return out
}

// A process ID that was reused is not a worker: the start time differs.
func TestAdoptIgnoresAReusedProcessID(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	// A row for a process that is alive, with another start time.
	_, piID := helloPi(t, w.node, "pi-old", "/work/old", true) // stands for the old worker's session at the gateway
	row := workerRow{ID: "w_old", Harness: "opencode", Project: "shop", Path: "/x", Owner: w.ownerID(), NativeID: "ses_1", SessionID: piID,
		PID: os.Getpid(), PGID: os.Getpid(), StartToken: "not-this-run", StartedAt: time.Now(), LastActive: time.Now()}
	if err := w.d.st.saveWorker(row); err != nil {
		t.Fatal(err)
	}
	w.d.Stop()
	w.node.restart()
	if w.d.workerCount() != 0 {
		t.Fatal("a reused process ID was adopted")
	}
	if !alive(os.Getpid()) {
		t.Fatal("the test process was killed")
	}
	w.cli = cliClient(t, w.node)
	w.workerStopped(t, g, protocol.StopLost)
}

// ---- the owner session ----

// A worker's task and its recent end are in the workers view, and the view can
// be kept to the local Claude session that owns the worker.
func TestWorkersQueryTaskRecentAndOwner(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	repo := newRepo(t, "shop")
	w.register(t, repo)
	owner := w.ownerID()
	const claudeID = "11111111-2222-3333-4444-555555555555"
	w.d.mu.Lock()
	w.d.sessions[key("claude", claudeID)] = &localSession{
		info: protocol.SessionInfo{Harness: "claude", NativeID: claudeID}, sessionID: owner}
	w.d.mu.Unlock()

	res := w.mustStart(t, protocol.WorkerStartRequest{Model: "fake/m1", Project: "shop", Harness: "opencode", Task: "say ok\nand then more"})
	query := func(q protocol.WorkersQuery) []protocol.WorkerView {
		t.Helper()
		var r protocol.WorkersResult
		json.Unmarshal(w.cli.mustCall("workers", q), &r)
		return r.Workers
	}
	eventually(t, "the task of the running worker", func() bool {
		ws := query(protocol.WorkersQuery{OwnerClaude: claudeID, Recent: true})
		return len(ws) == 1 && ws[0].Task == "say ok" && ws[0].EndStatus == ""
	})
	if ws := query(protocol.WorkersQuery{OwnerClaude: "another-claude"}); len(ws) != 0 {
		t.Fatalf("another Claude session sees workers: %+v", ws)
	}
	if ws := query(protocol.WorkersQuery{}); len(ws) != 1 || ws[0].Task != "say ok" {
		t.Fatalf("the plain view: %+v", ws)
	}

	w.cli.mustCall("worker_stop", protocol.WorkerStopRequest{Session: res.SessionID})
	eventually(t, "the daemon forgot the running worker", func() bool { return w.d.workerCount() == 0 })
	eventually(t, "the ended worker is recent", func() bool {
		ws := query(protocol.WorkersQuery{OwnerClaude: claudeID, Recent: true})
		return len(ws) == 1 && ws[0].SessionID == res.SessionID && ws[0].EndStatus == protocol.StatusStopped &&
			ws[0].EndNote != "" && ws[0].EndedAt > 0 && ws[0].Task == "say ok"
	})
	if got := w.d.recentWorkers(time.Now().Add(recentWindow + time.Second)); len(got) != 0 {
		t.Fatalf("an end past the window is still recent: %+v", got)
	}
	// Without the flag no end facts are added: the gateway keeps the session
	// as an offline one, as it did before.
	for _, v := range query(protocol.WorkersQuery{OwnerClaude: claudeID}) {
		if v.EndStatus != "" || v.EndedAt != 0 || v.EndNote != "" {
			t.Fatalf("the plain view carries an end: %+v", v)
		}
	}
}

func TestOwnerSessionIsRegisteredPerMachine(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	a := startNode(t, g, nodeOpts{})
	b := startNode(t, g, nodeOpts{})
	ca, cb := cliClient(t, a), cliClient(t, b)
	var ia, ib protocol.OperatorInfo
	eventually(t, "both owner sessions", func() bool {
		json.Unmarshal(ca.mustCall("info", nil), &ia)
		json.Unmarshal(cb.mustCall("info", nil), &ib)
		return ia.OwnerSession != "" && ib.OwnerSession != ""
	})
	if ia.OwnerSession == ib.OwnerSession {
		t.Fatal("two machines share one owner session")
	}
	var r protocol.AgentsResult
	json.Unmarshal(ca.mustCall("list", protocol.QueryAgents{IncludeOwners: true}), &r)
	names := map[string]bool{}
	for _, v := range r.Agents {
		if protocol.IsOwner(v.Harness) {
			names[v.Profile.Name] = v.Online
		}
	}
	if !names[protocol.OwnerName(a.cfg.Hostname)] || !names[protocol.OwnerName(b.cfg.Hostname)] {
		t.Fatalf("owner sessions: %v", names)
	}
	// No session.new event for a person.
	if evs, _ := g.gw.Store().Events("session.new"); len(evs) != 0 {
		t.Errorf("session.new for the owner: %v", evs)
	}
	// The owner of a machine can message the owner of another one.
	var sent protocol.MessageSent
	json.Unmarshal(ca.mustCall("owner_send", protocol.OwnerSendRequest{To: ib.OwnerSession, Body: "hello other me"}), &sent)
	if sent.Message == nil {
		t.Fatal("no message")
	}
	eventually(t, "delivered to the other owner", func() bool { return messageState(t, cb, sent.Message.ID) == protocol.StateDelivered })
}

// Every operator method is recognized. Agent-only methods refuse the CLI;
// the other methods are served. This keeps the protocol and daemon together.
func TestEveryOperatorMethodIsServed(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{})
	cli := cliClient(t, n)
	eventually(t, "connected", func() bool { return n.d.ownerSessionID() != "" })
	for _, m := range protocol.OperatorMethods {
		_, err := cli.call(m, map[string]any{})
		if err != nil && (strings.Contains(err.Error(), "unknown method") || strings.Contains(err.Error(), "not available to cli")) {
			t.Errorf("%s: %v", m, err)
		}
	}
}

// All harnesses share the same cache: missing or partial reads must not erase
// a previous context pair, but compaction may legitimately lower the tokens.
func TestWorkerContextSurvivesMissingUsage(t *testing.T) {
	for _, harness := range []string{"opencode", "codex", "claude", "pi"} {
		t.Run(harness, func(t *testing.T) {
			d := &Daemon{}
			w := &worker{harness: harness}
			d.noteWorkerUsage(w, workerStats{ContextTokens: 84000, ContextLimit: 200000, TotalTokens: 100000})
			for _, missing := range []workerStats{{}, {ContextTokens: 100}, {ContextLimit: 1000000}} {
				d.noteWorkerUsage(w, missing)
				got := d.workerInfo(w)
				if got.ContextTokens != 84000 || got.ContextLimit != 200000 {
					t.Fatalf("missing usage erased context: %+v", got)
				}
			}
			if d.noteWorkerUsage(w, workerStats{ContextTokens: 84000, ContextLimit: 200000, TotalTokens: 100000}) {
				t.Fatal("recovering the same total counted as new activity")
			}
			d.noteWorkerUsage(w, workerStats{ContextTokens: 12000, ContextLimit: 1000000, TotalTokens: 110000})
			got := d.workerInfo(w)
			if got.ContextTokens != 12000 || got.ContextLimit != 1000000 {
				t.Fatalf("new context after compaction was not recorded: %+v", got)
			}
			// Completion notices read workerStats again, possibly after the harness
			// can no longer answer. They need the cached context too.
			st := d.workerStats(w)
			if st.ContextTokens != 12000 || st.ContextLimit != 1000000 {
				t.Fatalf("final stats lost cached context: %+v", st)
			}
		})
	}
}

// A harness that reports no context window (agy) keeps the tokens it does
// report, through a missing read and into the final notice. The limit stays 0
// so nothing invents a window size.
func TestWorkerContextWithoutLimit(t *testing.T) {
	d := &Daemon{}
	w := &worker{harness: "agy"}
	d.noteWorkerUsage(w, workerStats{ContextTokens: 10448, TotalTokens: 20557})
	if got := d.workerInfo(w); got.ContextTokens != 10448 || got.ContextLimit != 0 || got.Tokens != 20557 {
		t.Fatalf("token-only context not recorded: %+v", got)
	}
	d.noteWorkerUsage(w, workerStats{TotalTokens: 20557})
	if got := d.workerInfo(w); got.ContextTokens != 10448 || got.ContextLimit != 0 {
		t.Fatalf("a read without usage erased the token-only context: %+v", got)
	}
	if st := d.workerStats(w); st.ContextTokens != 10448 || st.ContextLimit != 0 {
		t.Fatalf("final stats lost the token-only context: %+v", st)
	}
}

// The run's tokens by kind reach the worker's session record, and a later read
// that reports less never lowers them (decision 0161).
func TestWorkerUsageByKindReachesTheSessionAndOnlyGrows(t *testing.T) {
	d := &Daemon{}
	w := &worker{harness: "claude"}
	if got := d.workerInfo(w); got.Usage != nil {
		t.Fatalf("a worker with no usage reports one: %+v", got.Usage)
	}
	d.noteWorkerUsage(w, workerStats{TotalTokens: 100, Usage: protocol.RunTokens{In: 60, Out: 40, CacheRead: 900}})
	d.noteWorkerUsage(w, workerStats{TotalTokens: 100, Usage: protocol.RunTokens{In: 10}})
	if got := d.workerInfo(w); got.Usage == nil || *got.Usage != (protocol.RunTokens{In: 60, Out: 40, CacheRead: 900}) {
		t.Fatalf("usage in the session record: %+v", got.Usage)
	}
}
