package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/niparis/agent-net/internal/mcpserver"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/testsock"
)

const envFakeCodexShim = "FAKE_CODEX_SHIM"

// ctoShim is the value of envFakeCodexShim that runs `agent-net cto-mcp --codex`.
const ctoShim = "cto"

// fakeCodexShim is `agent-net mcp --codex`, or `agent-net cto-mcp --codex`: the
// real server code, run by the test binary as a child of the test (which plays
// the Codex app server).
func fakeCodexShim() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	run := func() error {
		return mcpserver.RunCodex(ctx, os.Getenv("AGENT_NET_SOCKET"), mcpserver.Options{Version: "dev", NoAutoUpgrade: true})
	}
	if os.Getenv(envFakeCodexShim) == ctoShim {
		run = func() error { return mcpserver.RunCTOCodex(ctx, os.Getenv("AGENT_NET_SOCKET"), "dev") }
	}
	if err := run(); err != nil {
		os.Stderr.WriteString("shim: " + err.Error() + "\n")
	}
}

// ---- a fake shared Codex app server ----

type fakeThread struct {
	ID, Cwd, Name, Model, Status, Source string
	// DeveloperInstructions is what thread/start or thread/resume carried.
	DeveloperInstructions string
	Params                map[string]any
	Ephemeral             bool
	Parent                string
	// Flags are the activeFlags of an active thread, for example
	// "waitingOnApproval".
	Flags []string
	// unlisted keeps the thread out of thread/loaded/list.
	unlisted bool
}

type fakeSteer struct {
	Thread, Turn, ClientID, Text string
}

type fakeQueued struct {
	Thread, ClientID, Text string
}

// fakeShared speaks the part of the app-server protocol that the adapter uses,
// on a control socket in a fake Codex home. It runs in the test process, so its
// process ID is the test's: a child of the test is a child of "the app server".
type fakeShared struct {
	t    *testing.T
	home string

	mu           sync.Mutex
	threads      map[string]*fakeThread
	archived     map[string]*fakeThread
	archiveError string
	queued       []fakeQueued
	waiting      []fakeQueued
	queueReads   int
	// items replaces what thread/read answers for a thread.
	items map[string][]any
	// history replaces all the turns of a thread, oldest first.
	history map[string][]any
	// sends says what to do with the next thread/queue/add calls, in order.
	sends []string
	// steers holds the turn/steer calls, in order (decision 0180).
	steers []fakeSteer
	// turns holds the prompts of turn/start, in order.
	turns    []string
	conns    []*websocket.Conn
	reads    int
	autoTurn bool
	// noticeBeforeReply makes a queue call send the item/started notice for its
	// message on the same connection before it answers, so the daemon reads the
	// notice before the call returns.
	noticeBeforeReply bool
	// extraRoots counts skills/extraRoots/set calls. The real method is
	// server-wide, so any owner-session call would change every thread there.
	extraRoots int
	// unsubscribed and resumed hold the thread IDs of those calls, in order.
	unsubscribed, resumed, injected []string
	// unlisted keeps the threads of thread/start out of thread/loaded/list.
	unlisted bool
	// beforeStartReply runs before thread/start is answered.
	beforeStartReply func()
}

func startFakeShared(t *testing.T) *fakeShared {
	t.Helper()
	f := &fakeShared{t: t, home: shortDir(t), threads: map[string]*fakeThread{}}
	dir := filepath.Join(f.home, "app-server-control")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	f.serve(filepath.Join(dir, "app-server-control.sock"))
	return f
}

// startFakeSharedStopped is a fake app server whose process is running but
// whose control socket is not linked into the Codex home yet. It is the state
// after a reboot, where nothing has started the daemon. Like the real daemon,
// it listens on a short path; the link home/app-server-control/... is made by
// the fake `codex app-server daemon start`. target is the short path.
func startFakeSharedStopped(t *testing.T) (f *fakeShared, target string) {
	t.Helper()
	f = &fakeShared{t: t, home: shortDir(t), threads: map[string]*fakeThread{}}
	target = filepath.Join(shortDir(t), "ctl.sock")
	f.serve(target)
	return f, target
}

func (f *fakeShared) serve(sock string) {
	testsock.Skip(f.t)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		f.t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(f.handle)}
	go srv.Serve(ln)
	f.t.Cleanup(func() { srv.Close() })
}

func (f *fakeShared) set(th fakeThread) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.threads[th.ID] = &th
}

func (f *fakeShared) remove(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.threads, id)
}

// has says whether the app server holds the thread. A test that removed it
// reads true only after something resumed it.
func (f *fakeShared) has(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.threads[id]
	return ok
}

func (f *fakeShared) extraRootCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.extraRoots
}

func (f *fakeShared) steered() []fakeSteer {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeSteer(nil), f.steers...)
}

func (f *fakeShared) queue() []fakeQueued {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeQueued(nil), f.queued...)
}

// notifyWith sends one notification with params to every connected client.
func (f *fakeShared) notifyWith(method string, params any) {
	f.mu.Lock()
	conns := append([]*websocket.Conn(nil), f.conns...)
	f.mu.Unlock()
	b, _ := json.Marshal(map[string]any{"method": method, "params": params})
	for _, c := range conns {
		c.Write(context.Background(), websocket.MessageText, b)
	}
}

func (f *fakeShared) notify(method string) {
	f.mu.Lock()
	conns := append([]*websocket.Conn(nil), f.conns...)
	f.mu.Unlock()
	b, _ := json.Marshal(map[string]any{"method": method, "params": map[string]any{}})
	for _, c := range conns {
		c.Write(context.Background(), websocket.MessageText, b)
	}
}

func (f *fakeShared) handle(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	f.mu.Lock()
	f.conns = append(f.conns, c)
	f.mu.Unlock()
	for {
		_, data, err := c.Read(context.Background())
		if err != nil {
			return
		}
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(data, &m) != nil || len(m.ID) == 0 {
			continue
		}
		reply := func(result any, errMsg string) {
			out := map[string]any{"id": m.ID}
			if errMsg != "" {
				out["error"] = map[string]any{"code": -32600, "message": errMsg}
			} else {
				out["result"] = result
			}
			b, _ := json.Marshal(out)
			c.Write(context.Background(), websocket.MessageText, b)
		}
		var raw map[string]any
		json.Unmarshal(m.Params, &raw)
		var p struct {
			Cwd                 string `json:"cwd"`
			Model               string `json:"model"`
			DevInstr            string `json:"developerInstructions"`
			ThreadID            string `json:"threadId"`
			ClientUserMessageID string `json:"clientUserMessageId"`
			ExpectedTurnID      string `json:"expectedTurnId"`
			IncludeTurns        bool   `json:"includeTurns"`
			Input               []struct {
				Text string `json:"text"`
			} `json:"input"`
		}
		json.Unmarshal(m.Params, &p)
		f.mu.Lock()
		switch m.Method {
		case "initialize":
			f.mu.Unlock()
			reply(map[string]any{"userAgent": "fake", "codexHome": f.home}, "")
			continue
		case "thread/inject_items":
			var p struct {
				ThreadID string `json:"threadId"`
				Items    []struct {
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"items"`
			}
			json.Unmarshal(m.Params, &p)
			f.injected = append(f.injected, p.ThreadID)
			if th := f.threads[p.ThreadID]; th != nil && len(p.Items) > 0 && len(p.Items[0].Content) > 0 {
				th.DeveloperInstructions = p.Items[0].Content[0].Text
			}
			f.mu.Unlock()
			reply(map[string]any{}, "")
			continue
		case "thread/archive":
			if f.archiveError != "" {
				msg := f.archiveError
				f.mu.Unlock()
				reply(nil, msg)
				continue
			}
			if f.archived == nil {
				f.archived = map[string]*fakeThread{}
			}
			f.archived[p.ThreadID] = f.threads[p.ThreadID]
			delete(f.threads, p.ThreadID)
			f.mu.Unlock()
			reply(map[string]any{}, "")
			f.notifyWith("thread/archived", map[string]any{"threadId": p.ThreadID})
			continue
		case "thread/unsubscribe":
			f.unsubscribed = append(f.unsubscribed, p.ThreadID)
			f.mu.Unlock()
			reply(map[string]any{}, "")
			continue
		case "thread/resume":
			id := p.ThreadID
			f.resumed = append(f.resumed, id)
			if f.archived[id] != nil {
				f.mu.Unlock()
				reply(nil, "session "+id+" is archived. Run codex unarchive first")
				continue
			}
			var params map[string]any
			json.Unmarshal(m.Params, &params)
			// Policy fields on a subscription do not replace the loaded thread's
			// source, activity or display metadata.
			th := f.threads[id]
			if th == nil {
				th = &fakeThread{ID: id, Status: "idle", Source: "appServer"}
				f.threads[id] = th
			}
			th.Params = params
			if p.Cwd != "" {
				th.Cwd = p.Cwd
			}
			if p.Model != "" {
				th.Model = p.Model
			}
			if p.DevInstr != "" {
				th.DeveloperInstructions = p.DevInstr
			}
			f.mu.Unlock()
			resumed := map[string]any{"id": id}
			if raw["excludeTurns"] != true {
				resumed["turns"] = f.turnsOf(id)
			}
			reply(map[string]any{"thread": resumed}, "")
			f.notify("thread/started")
			continue
		case "thread/turns/list":
			f.mu.Unlock()
			reply(fakeTurnsPage(f.turnsOf(p.ThreadID), raw), "")
			continue
		case "thread/unarchive":
			f.threads[p.ThreadID] = f.archived[p.ThreadID]
			delete(f.archived, p.ThreadID)
			f.mu.Unlock()
			reply(map[string]any{}, "")
			continue
		case "thread/start":
			id := protocol.NewID("thread")
			var params map[string]any
			json.Unmarshal(m.Params, &params)
			f.threads[id] = &fakeThread{ID: id, Cwd: p.Cwd, Model: p.Model, Status: "idle", Source: "appServer", DeveloperInstructions: p.DevInstr, Params: params, unlisted: f.unlisted}
			before := f.beforeStartReply
			f.mu.Unlock()
			if before != nil {
				before()
			}
			reply(map[string]any{"thread": map[string]any{"id": id}, "model": firstNonEmpty(p.Model, "fake-model")}, "")
			f.notify("thread/started")
			continue
		case "thread/loaded/list":
			ids := []string{}
			for id, th := range f.threads {
				if !th.unlisted {
					ids = append(ids, id)
				}
			}
			f.mu.Unlock()
			reply(map[string]any{"data": ids, "nextCursor": nil}, "")
			continue
		case "thread/read":
			var th fakeThread
			thread := f.threads[p.ThreadID]
			if thread != nil {
				th = *thread
			}
			f.reads++
			f.mu.Unlock()
			if thread == nil {
				reply(nil, "thread not loaded")
				continue
			}
			var src any = th.Source
			if th.Source == "subAgent" {
				src = map[string]any{"subAgent": "review"}
			}
			var parent, name any
			if th.Parent != "" {
				parent = th.Parent
			}
			if th.Name != "" {
				name = th.Name
			}
			status := map[string]any{"type": th.Status}
			if th.Status == "active" {
				status["activeFlags"] = append([]string{}, th.Flags...)
			}
			turns := []any{}
			if p.IncludeTurns {
				turns = f.turnsOf(th.ID)
			}
			reply(map[string]any{"thread": map[string]any{"id": th.ID, "cwd": th.Cwd, "name": name, "model": th.Model,
				"ephemeral": th.Ephemeral, "parentThreadId": parent, "source": src, "status": status, "turns": turns}}, "")
			continue
		case "skills/extraRoots/set":
			f.extraRoots++
			f.mu.Unlock()
			reply(map[string]any{}, "")
			continue
		case "thread/queue/list":
			f.queueReads++
			var data []map[string]any
			for _, q := range f.waiting {
				if q.Thread == p.ThreadID {
					data = append(data, map[string]any{"id": q.ClientID, "clientUserMessageId": q.ClientID})
				}
			}
			f.mu.Unlock()
			reply(map[string]any{"data": data, "nextCursor": nil}, "")
			continue
		case "thread/queue/start":
			var params struct {
				QueuedSubmissionID string `json:"queuedSubmissionId"`
			}
			json.Unmarshal(m.Params, &params)
			for i, q := range f.waiting {
				if q.Thread == p.ThreadID && q.ClientID == params.QueuedSubmissionID {
					f.turns = append(f.turns, q.Text)
					f.waiting = append(f.waiting[:i], f.waiting[i+1:]...)
					break
				}
			}
			f.mu.Unlock()
			reply(map[string]any{"turn": map[string]any{"id": "turn-fake"}}, "")
			continue
		case "turn/start":
			text := ""
			if len(p.Input) > 0 {
				text = p.Input[0].Text
			}
			f.turns = append(f.turns, text)
			f.mu.Unlock()
			reply(map[string]any{"turn": map[string]any{"id": "turn-fake"}}, "")
			continue
		case "turn/steer":
			text := ""
			if len(p.Input) > 0 {
				text = p.Input[0].Text
			}
			f.steers = append(f.steers, fakeSteer{p.ThreadID, p.ExpectedTurnID, p.ClientUserMessageID, text})
			f.mu.Unlock()
			reply(map[string]any{"turnId": p.ExpectedTurnID}, "")
			continue
		case "thread/queue/add":
			if f.threads[p.ThreadID] == nil {
				f.mu.Unlock()
				reply(nil, "thread not found")
				continue
			}
			text := ""
			if len(p.Input) > 0 {
				text = p.Input[0].Text
			}
			send := ""
			if len(f.sends) > 0 {
				send, f.sends = f.sends[0], f.sends[1:]
			}
			if send == "drop" || send == "refuse" {
				f.mu.Unlock()
				if send == "drop" {
					c.CloseNow()
					return
				}
				reply(nil, "queue is full")
				continue
			}
			if send == "take and drop" {
				f.queued = append(f.queued, fakeQueued{p.ThreadID, p.ClientUserMessageID, text})
				if f.history == nil {
					f.history = map[string][]any{}
				}
				f.history[p.ThreadID] = append(f.history[p.ThreadID], fakeTurn(p.ClientUserMessageID, text, "codex done", 0))
				f.mu.Unlock()
				c.CloseNow()
				return
			}
			f.queued = append(f.queued, fakeQueued{p.ThreadID, p.ClientUserMessageID, text})
			f.waiting = append(f.waiting, fakeQueued{p.ThreadID, p.ClientUserMessageID, text})
			autoTurn := f.autoTurn
			if autoTurn {
				f.turns = append(f.turns, text)
			}
			noticeFirst := f.noticeBeforeReply
			f.mu.Unlock()
			if send == "queue and drop" {
				c.CloseNow()
				return
			}
			if noticeFirst {
				b, _ := json.Marshal(map[string]any{"method": "item/started", "params": map[string]any{
					"threadId": p.ThreadID,
					"item":     map[string]any{"type": "userMessage", "clientId": p.ClientUserMessageID, "content": []any{}},
				}})
				c.Write(context.Background(), websocket.MessageText, b)
			}
			reply(map[string]any{"queuedSubmission": map[string]any{"id": "q1"}}, "")
			if autoTurn {
				f.notifyWith("item/started", map[string]any{"threadId": p.ThreadID, "item": map[string]any{"type": "userMessage", "clientId": p.ClientUserMessageID}})
				f.notifyWith("turn/completed", map[string]any{"threadId": p.ThreadID, "turn": map[string]any{"id": "turn-fake", "status": "completed"}})
			}
			continue
		}
		f.mu.Unlock()
		reply(nil, "unknown method "+m.Method)
	}
}

// turnsOf is a thread's turns, oldest first.
func (f *fakeShared) turnsOf(thread string) []any {
	f.mu.Lock()
	defer f.mu.Unlock()
	if turns, set := f.history[thread]; set {
		return slices.Clone(turns)
	}
	if items, set := f.items[thread]; set {
		return []any{map[string]any{"items": items}}
	}
	turns := []any{}
	for _, q := range f.queued {
		if q.Thread == thread {
			turns = append(turns, map[string]any{"items": []any{
				map[string]any{"type": "userMessage", "content": []any{map[string]any{"type": "text", "text": q.Text}}},
				map[string]any{"type": "agentMessage", "text": "codex done"},
			}})
		}
	}
	return turns
}

func codexNode(t *testing.T, g *testGateway, f *fakeShared) *node {
	t.Helper()
	return startNode(t, g, nodeOpts{cmdline: "pi", cfg: func(c *Config) { c.CodexHome = f.home; c.CodexInterval = time.Second }})
}

// codexAgents lists the Codex sessions the gateway knows, by native thread.
func codexAgents(t *testing.T, lc *localClient) map[string]protocol.AgentView {
	t.Helper()
	res := lc.mustCall("list", map[string]any{"harness": "codex", "online_only": true})
	var r struct {
		Agents []protocol.AgentView `json:"agents"`
	}
	json.Unmarshal(res, &r)
	out := map[string]protocol.AgentView{}
	for _, a := range r.Agents {
		out[a.Cwd] = a
	}
	return out
}

func TestCodexDiscovery(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	f := startFakeShared(t)
	f.set(fakeThread{ID: "t-open", Cwd: "/work/api", Name: "api work", Model: "gpt-x", Status: "idle", Source: "cli"})
	f.set(fakeThread{ID: "t-busy", Cwd: "/work/web", Status: "active", Source: "vscode"})
	f.set(fakeThread{ID: "t-exec", Cwd: "/work/ci", Status: "idle", Source: "exec"})
	f.set(fakeThread{ID: "t-eph", Cwd: "/work/x", Status: "idle", Source: "cli", Ephemeral: true})
	f.set(fakeThread{ID: "t-sub", Cwd: "/work/x", Status: "idle", Source: "subAgent"})
	f.set(fakeThread{ID: "t-child", Cwd: "/work/x", Status: "idle", Source: "cli", Parent: "t-open"})
	n := codexNode(t, g, f)
	cli := cliClient(t, n)

	eventually(t, "three open threads are sessions", func() bool { return len(codexAgents(t, cli)) == 3 })
	got := codexAgents(t, cli)
	if a := got["/work/api"]; a.Profile.Name != "api" || a.Title != "api work" || a.Status != "idle" || a.Mode != protocol.ModeUnknown || a.Model != "gpt-x" || a.Cwd != "/work/api" {
		t.Fatalf("t-open: %+v", a)
	}
	if a := got["/work/web"]; a.Profile.Name != "web" || a.Title != "" || a.Status != "busy" {
		t.Fatalf("t-busy: %+v", a)
	}
	if a := got["/work/ci"]; a.Mode != protocol.ModeBackground {
		t.Fatalf("t-exec: %+v", a)
	}
	if _, ok := got["/work/x"]; ok {
		t.Fatal("an ephemeral thread, a sub-agent and a child thread must not be sessions")
	}

	// A status change and a closed thread follow, driven by notifications.
	f.set(fakeThread{ID: "t-busy", Cwd: "/work/web", Status: "idle", Source: "vscode"})
	f.remove("t-exec")
	f.notify("thread/status/changed")
	eventually(t, "status and removal follow", func() bool {
		g := codexAgents(t, cli)
		return len(g) == 2 && g["/work/web"].Status == "idle"
	})
}

// The gateway handshake captures sessions to push after connecting. Discovery
// can remove one before that captured push runs; it must not bring it back.
func TestCodexDiscoveryDiscardsRemovedRegistration(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	f := startFakeShared(t)
	f.set(fakeThread{ID: "t-open", Cwd: "/work/api", Status: "idle", Source: "cli"})
	n := codexNode(t, g, f)
	cli := cliClient(t, n)
	eventually(t, "thread registered", func() bool {
		return n.d.SessionID("codex", "t-open") != "" && len(codexAgents(t, cli)) == 1
	})
	n.d.mu.Lock()
	pending := n.d.sessions[key("codex", "t-open")]
	n.d.mu.Unlock()

	f.remove("t-open")
	f.notify("thread/closed")
	eventually(t, "thread removed", func() bool {
		return n.d.SessionID("codex", "t-open") == "" && len(codexAgents(t, cli)) == 0
	})
	n.d.pushSession(pending)
	if got := codexAgents(t, cli); len(got) != 0 {
		t.Fatalf("delayed registration resurrected a removed thread: %+v", got)
	}
}

func TestCodexDiscoveryRemovesInFlightRegistration(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	started, release := make(chan struct{}), make(chan struct{})
	var unblock sync.Once
	defer unblock.Do(func() { close(release) })
	n := startNode(t, g, nodeOpts{cfg: func(c *Config) {
		c.testGatewayCall = func(_ context.Context, method string, params any) (json.RawMessage, bool, error) {
			if method == "session.upsert" && params.(protocol.SessionUpsert).Session.NativeID == "t-open" {
				close(started)
				<-release
			}
			return nil, false, nil
		}
	}})
	cli := cliClient(t, n)
	done := make(chan struct{})
	go func() {
		n.d.SetSessions("codex", []protocol.SessionInfo{{NativeID: "t-open", Cwd: "/work/api", Status: "idle"}})
		close(done)
	}()
	select {
	case <-started:
	case <-time.After(scaled(5 * time.Second)):
		t.Fatal("registration did not start")
	}
	// Discovery removes the thread before registration returns its gateway ID,
	// so SetSessions cannot send a remove yet.
	n.d.SetSessions("codex", nil)
	unblock.Do(func() { close(release) })
	select {
	case <-done:
	case <-time.After(scaled(5 * time.Second)):
		t.Fatal("registration did not finish")
	}
	if got := codexAgents(t, cli); len(got) != 0 {
		t.Fatalf("in-flight registration resurrected a removed thread: %+v", got)
	}
}

func TestCodexRegistrationPreservesLatestStatus(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	started, release := make(chan struct{}), make(chan struct{})
	var unblock sync.Once
	defer unblock.Do(func() { close(release) })
	n := startNode(t, g, nodeOpts{cfg: func(c *Config) {
		c.testGatewayCall = func(_ context.Context, method string, params any) (json.RawMessage, bool, error) {
			if method == "session.upsert" {
				in := params.(protocol.SessionUpsert).Session
				if in.NativeID == "t-open" && in.Status == "busy" {
					close(started)
					<-release
				}
			}
			return nil, false, nil
		}
	}})
	cli := cliClient(t, n)
	n.d.SetSessions("codex", []protocol.SessionInfo{{NativeID: "t-open", Cwd: "/work/api", Status: "idle"}})
	n.d.mu.Lock()
	ls := n.d.sessions[key("codex", "t-open")]
	ls.info.Status = "busy"
	n.d.mu.Unlock()
	oldDone, newDone := make(chan struct{}), make(chan struct{})
	go func() { n.d.pushSession(ls); close(oldDone) }()
	select {
	case <-started:
	case <-time.After(scaled(5 * time.Second)):
		t.Fatal("busy registration did not start")
	}
	n.d.mu.Lock()
	ls.info.Status = "idle"
	n.d.mu.Unlock()
	go func() { n.d.pushSession(ls); close(newDone) }()
	// Without serialization the idle update completes while the older busy
	// update is held. With it, the newer call waits for the older call.
	select {
	case <-newDone:
	case <-time.After(100 * time.Millisecond):
	}
	unblock.Do(func() { close(release) })
	for _, done := range []chan struct{}{oldDone, newDone} {
		select {
		case <-done:
		case <-time.After(scaled(5 * time.Second)):
			t.Fatal("registration did not finish")
		}
	}
	if got := codexAgents(t, cli)["/work/api"].Status; got != "idle" {
		t.Fatalf("older registration overwrote idle status: %s", got)
	}
}

func TestCodexKeepsWorkerSession(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	f := startFakeShared(t)
	n := codexNode(t, g, f)
	cli := cliClient(t, n)
	// A worker's session is registered by the worker code, not found by
	// discovery. A discovery pass must not drop it.
	ls := &localSession{owned: true, info: protocol.SessionInfo{Harness: "codex", NativeID: "w-thread", Cwd: "/work/w",
		Name: "codex worker", Status: "idle", Delivery: "codex-app-server"}}
	n.d.mu.Lock()
	n.d.sessions[key("codex", "w-thread")] = ls
	n.d.mu.Unlock()
	n.d.pushSession(ls)
	eventually(t, "worker session registered", func() bool { return codexAgents(t, cli)["/work/w"].SessionID != "" })
	f.set(fakeThread{ID: "t1", Cwd: "/work/a", Status: "idle", Source: "cli"})
	f.notify("thread/started")
	eventually(t, "discovery ran", func() bool { return len(codexAgents(t, cli)) == 2 })
	n.d.SetSessions("codex", nil)
	if _, ok := codexAgents(t, cli)["/work/w"]; !ok {
		t.Fatal("discovery dropped the worker's session")
	}
}

func TestCodexDeliveryQueuesFramedMessage(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	f := startFakeShared(t)
	f.set(fakeThread{ID: "t1", Cwd: "/work/a", Name: "alpha", Status: "idle", Source: "cli"})
	n := codexNode(t, g, f)
	pi, _ := helloPi(t, n, "np", "/work/pi", true)
	eventually(t, "thread is a session", func() bool { return n.d.SessionID("codex", "t1") != "" })
	codexID := n.d.SessionID("codex", "t1")

	m := sendResult(t, pi.mustCall("send", map[string]any{"to": codexID, "body": "please review the diff"}))
	eventually(t, "queued", func() bool { return len(f.queue()) == 1 })
	q := f.queue()[0]
	if q.Thread != "t1" || q.ClientID != m.ID {
		t.Fatalf("queue entry: %+v (message %s)", q, m.ID)
	}
	for _, want := range []string{"please review the diff", "[agent-net] request " + m.ID, "not your user", "agent_message_reply"} {
		if !strings.Contains(q.Text, want) {
			t.Fatalf("frame lacks %q:\n%s", want, q.Text)
		}
	}
	if strings.Index(q.Text, "please review the diff") > strings.Index(q.Text, "[agent-net] request "+m.ID) {
		t.Fatalf("the body must precede the message footer:\n%s", q.Text)
	}
	eventually(t, "state delivered", func() bool { return messageState(t, pi, m.ID) == protocol.StateDelivered })

	// A thread that closed cannot take a message.
	f.remove("t1")
	f.notify("thread/closed")
	eventually(t, "thread gone", func() bool { return !n.d.adapters["codex"].(*codexAdapter).isThread("t1") })
	res := n.d.adapters["codex"].Deliver(context.Background(), protocol.SessionInfo{NativeID: "t1"}, m)
	if res.Delivered || !strings.Contains(res.Detail, "not open") {
		t.Fatalf("delivery to a closed thread: %+v", res)
	}
}

func TestCodexFrameKinds(t *testing.T) {
	base := protocol.Message{ID: "m1", From: "s1", FromName: "bob", FromHarness: "claude", ConversationID: "c1", Body: "hello\n"}
	if got := codexFrame(base); !strings.Contains(got, "conv c1") || !strings.HasPrefix(got, "hello\n\n[agent-net]") {
		t.Fatalf("plain: %q", got)
	}
	w := base
	w.FromWorker = true
	if got := codexFrame(w); !strings.Contains(got, "worker model output") {
		t.Fatalf("worker: %q", got)
	}
	o := base
	o.FromHarness, o.FromWorker = protocol.OwnerHarness, true
	if got := codexFrame(o); !strings.Contains(got, "from your user in person") || strings.Contains(got, "model output") {
		t.Fatalf("owner: %q", got)
	}
	r := base
	r.Type, r.ParentID = protocol.TypeReply, "m0"
	if got := codexFrame(r); !strings.Contains(got, "no reply needed") || !strings.Contains(got, "re m0") {
		t.Fatalf("reply: %q", got)
	}
	b := r
	b.Batch = []protocol.Message{
		{ID: "m2", From: "s1", FromName: "bob", FromHarness: "claude", Type: protocol.TypeReply},
		{ID: "m3", From: "s2", FromName: "carol", FromHarness: "pi", Type: protocol.TypeRequest},
	}
	if got := codexFrame(b); !strings.Contains(got, "batch of 2 held messages, newest from bob (claude, session s1)") ||
		strings.Contains(got, "[agent-net] reply ") || strings.Contains(got, "No answer is needed") || strings.Contains(got, "unknown") {
		t.Fatalf("batch: %q", got)
	}
}

// ---- the MCP shim ----

// codexShim runs the real `agent-net mcp --codex` code as a child of the test.
type codexShim struct {
	t   *testing.T
	cmd *exec.Cmd
	in  *json.Encoder
	out *bufio.Scanner
	id  int
	// initialized is the shim's answer to initialize.
	initialized json.RawMessage
}

func startCodexShim(t *testing.T, n *node) *codexShim {
	t.Helper()
	return startShim(t, n, "1")
}

func startShim(t *testing.T, n *node, kind string) *codexShim {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=XXX")
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, helperEnv+"=") { // the shim is not the fake MCP server
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, envFakeCodexShim+"="+kind, "AGENT_NET_SOCKET="+n.sock)
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stdin.Close(); cmd.Process.Kill(); cmd.Wait() })
	s := &codexShim{t: t, cmd: cmd, in: json.NewEncoder(stdin), out: bufio.NewScanner(stdout)}
	s.out.Buffer(make([]byte, 0, 1<<16), 1<<20)
	s.initialized, _ = s.call("initialize", map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "codex", "version": "0"}})
	s.in.Encode(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	return s
}

// call sends one request and returns its result, or the text of the error.
func (s *codexShim) call(method string, params any) (json.RawMessage, string) {
	s.t.Helper()
	s.id++
	s.in.Encode(map[string]any{"jsonrpc": "2.0", "id": s.id, "method": method, "params": params})
	for s.out.Scan() {
		var m struct {
			ID     *int            `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(s.out.Bytes(), &m) != nil || m.ID == nil || *m.ID != s.id {
			continue
		}
		if m.Error != nil {
			return nil, m.Error.Message
		}
		return m.Result, ""
	}
	s.t.Fatalf("the shim ended while waiting for %s", method)
	return nil, ""
}

// tool calls an agent-net tool as Codex does, with the thread in _meta.
func (s *codexShim) tool(thread, name string, args any) (text string, isErr bool) {
	s.t.Helper()
	p := map[string]any{"name": name, "arguments": args}
	if thread != "" {
		p["_meta"] = map[string]any{"threadId": thread, "sessionId": thread}
	}
	res, errMsg := s.call("tools/call", p)
	if errMsg != "" {
		return errMsg, true
	}
	var r struct {
		IsError bool `json:"isError"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	json.Unmarshal(res, &r)
	for _, c := range r.Content {
		text += c.Text
	}
	return text, r.IsError
}

func TestCodexShimSendsAsItsThread(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	f := startFakeShared(t)
	f.set(fakeThread{ID: "t1", Cwd: "/work/a", Name: "alpha", Status: "idle", Source: "cli"})
	f.set(fakeThread{ID: "t2", Cwd: "/work/b", Name: "beta", Status: "idle", Source: "cli"})
	n := codexNode(t, g, f)
	pi, piID := helloPi(t, n, "np", "/work/pi", true)
	eventually(t, "threads are sessions", func() bool { return n.d.SessionID("codex", "t1") != "" && n.d.SessionID("codex", "t2") != "" })

	sh := startCodexShim(t, n)

	// Without a thread in _meta, a tool that needs a session fails.
	if txt, isErr := sh.tool("", "agent_message_send", map[string]any{"to": piID, "body": "x"}); !isErr || !strings.Contains(txt, "bound session") {
		t.Fatalf("send without a thread: %q %v", txt, isErr)
	}
	// With a thread, the message is from that thread's session.
	txt, isErr := sh.tool("t1", "agent_message_send", map[string]any{"to": piID, "body": "hello from t1"})
	if isErr {
		t.Fatalf("send: %s", txt)
	}
	got := pi.nextPush()
	if got.Body != "hello from t1" || got.From != n.d.SessionID("codex", "t1") || got.FromHarness != "codex" {
		t.Fatalf("message: %+v", got)
	}
	// The same process serves another thread as that thread.
	if txt, isErr := sh.tool("t2", "agent_message_send", map[string]any{"to": piID, "body": "hello from t2"}); isErr {
		t.Fatalf("send t2: %s", txt)
	}
	if got := pi.nextPush(); got.From != n.d.SessionID("codex", "t2") {
		t.Fatalf("t2 message: %+v", got)
	}
	// A thread the daemon did not discover is refused.
	if txt, isErr := sh.tool("0badbad0", "agent_message_send", map[string]any{"to": piID, "body": "forged"}); !isErr || !strings.Contains(txt, "not discovered") {
		t.Fatalf("unknown thread: %q %v", txt, isErr)
	}
	// agent_message_reply to a message that was sent to the thread comes from the thread.
	m := sendResult(t, pi.mustCall("send", map[string]any{"to": n.d.SessionID("codex", "t1"), "body": "question"}))
	if txt, isErr := sh.tool("t1", "agent_message_reply", map[string]any{"message": m.ID, "body": "answer"}); isErr {
		t.Fatalf("reply: %s", txt)
	}
	if got := pi.nextPush(); got.Body != "answer" || got.ParentID != m.ID {
		t.Fatalf("reply: %+v", got)
	}
}

// A tool call can arrive before the next periodic discovery of its new thread.
func TestCodexHelloDiscoversNewThread(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	f := startFakeShared(t)
	f.set(fakeThread{ID: "old-thread", Cwd: "/work/old", Status: "idle", Source: "cli"})
	n := startNode(t, g, nodeOpts{cmdline: "pi", cfg: func(c *Config) {
		c.CodexHome = f.home
		c.CodexInterval = time.Hour
	}})
	ca := n.d.adapters["codex"].(*codexAdapter)
	eventually(t, "initial discovery finished", func() bool { return n.d.SessionID("codex", "old-thread") != "" })
	if ca.serverPID() == 0 {
		t.Fatal("not connected to shared server")
	}
	f.set(fakeThread{ID: "new-thread", Cwd: "/work/new", Status: "idle", Source: "cli"})
	sh := startCodexShim(t, n)
	if txt, isErr := sh.tool("new-thread", "agent_announce", map[string]any{"task": "new task"}); isErr {
		t.Fatalf("first call of new thread: %s", txt)
	}
	if n.d.SessionID("codex", "new-thread") == "" {
		t.Fatal("thread was not registered")
	}
}

// A terminal may call its first tool just after starting the shared server,
// before the adapter's next connection attempt.
func TestCodexHelloWaitsForServer(t *testing.T) {
	testsock.Skip(t)
	g := startGateway(t, t.TempDir(), "")
	home := shortDir(t)
	n := startNode(t, g, nodeOpts{cfg: func(c *Config) {
		c.CodexHome = home
		c.CodexInterval = 200 * time.Millisecond
	}})
	sh := startCodexShim(t, n)
	lc := &localConn{d: n.d}
	result := make(chan error, 1)
	go func() {
		_, err := lc.helloCodexMCP(helloParams{}, sh.cmd.Process.Pid)
		result <- err
	}()
	select {
	case err := <-result:
		t.Fatalf("hello returned before the server started: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	f := &fakeShared{t: t, home: home, threads: map[string]*fakeThread{}}
	dir := filepath.Join(home, "app-server-control")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", filepath.Join(dir, "app-server-control.sock"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(f.handle)}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("hello after server started: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("hello did not wait for the server")
	}
}

func TestCodexHelloPeerChecks(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	f := startFakeShared(t)
	f.set(fakeThread{ID: "t1", Cwd: "/work/a", Status: "idle", Source: "cli"})
	n := codexNode(t, g, f)
	eventually(t, "thread is a session", func() bool { return n.d.SessionID("codex", "t1") != "" })

	// This test process is the fake app server, but a client that is not its
	// child (this process connects itself) fails the parent check.
	lc := dialLocal(t, n.sock)
	_, err := lc.call("hello", map[string]any{"client": "mcp", "harness": "codex", "native_id": "t1", "protocol": protocol.LocalProtocol})
	if err == nil || !strings.Contains(err.Error(), "parent process is not the Codex app server") {
		t.Fatalf("hello from a non-child: %v", err)
	}
	// A daemon with no Codex connection refuses as well.
	g2 := startGateway(t, t.TempDir(), "")
	n2 := startNode(t, g2, nodeOpts{})
	lc2 := dialLocal(t, n2.sock)
	if _, err := lc2.call("hello", map[string]any{"client": "mcp", "harness": "codex", "protocol": protocol.LocalProtocol}); err == nil ||
		!strings.Contains(err.Error(), "not connected to a Codex app server") {
		t.Fatalf("hello with no server: %v", err)
	}
	// The adapter knows the process behind the socket: this process.
	if got := n.d.adapters["codex"].(*codexAdapter).serverPID(); got != os.Getpid() {
		t.Fatalf("server pid %d, want %d", got, os.Getpid())
	}
}

func TestCodexDiscoveryWaitsForServer(t *testing.T) {
	testsock.Skip(t)
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	home := shortDir(t)
	n := startNode(t, g, nodeOpts{cfg: func(c *Config) { c.CodexHome = home; c.CodexInterval = 50 * time.Millisecond }})
	cli := cliClient(t, n)
	if len(codexAgents(t, cli)) != 0 {
		t.Fatal("no server, no sessions")
	}
	// The server appears later, in the same home.
	f := &fakeShared{t: t, home: home, threads: map[string]*fakeThread{}}
	dir := filepath.Join(home, "app-server-control")
	os.MkdirAll(dir, 0o700)
	ln, err := net.Listen("unix", filepath.Join(dir, "app-server-control.sock"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(f.handle)}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	f.set(fakeThread{ID: "late", Cwd: "/work/late", Status: "idle", Source: "cli"})
	eventually(t, "late thread found", func() bool { _, ok := codexAgents(t, cli)["/work/late"]; return ok })
}

func TestCodexFramesShowCitedNotes(t *testing.T) {
	m := protocol.Message{ID: "m1", From: "s1", FromName: "bob", FromHarness: "claude", Body: "see m_c0f041a063cd1359",
		CitedNotes: []string{"cited m_c0f041a063cd1359: from a (session s_a) to b at 2026-11-09 07:31 UTC, request: \"ok\""}}
	want := "\n[agent-net] " + m.CitedNotes[0]
	if got := codexFrame(m); !strings.Contains(got, want) {
		t.Fatalf("codexFrame: %q", got)
	}
	if got := codexWorkerText(m); !strings.Contains(got, want) {
		t.Fatalf("codexWorkerText: %q", got)
	}
}

func TestCodexShutdownThreadGoesOffline(t *testing.T) {
	isolateCodexTest(t)
	g := startGateway(t, t.TempDir(), "")
	f := startFakeShared(t)
	cwd := t.TempDir()
	f.set(fakeThread{ID: "quit-thread", Cwd: cwd, Source: "appServer", Status: "idle"})
	n := codexNode(t, g, f)
	cli := cliClient(t, n)
	eventually(t, "thread online", func() bool { return len(codexAgents(t, cli)) == 1 })
	// Core shutdown can leave the entry listed until subscribers disconnect.
	f.set(fakeThread{ID: "quit-thread", Cwd: cwd, Source: "appServer", Status: "notLoaded"})
	f.notifyWith("thread/status/changed", map[string]any{"threadId": "quit-thread", "status": map[string]any{"type": "notLoaded"}})
	eventually(t, "shutdown thread offline despite its loaded entry", func() bool {
		return n.d.SessionID("codex", "quit-thread") == "" && len(codexAgents(t, cli)) == 0
	})
	n.d.ownerCodexMu.Lock()
	retained := n.d.ownerCodex["quit-thread"] != nil
	n.d.ownerCodexMu.Unlock()
	if retained {
		t.Fatal("shutdown thread still holds its retained subscription")
	}
}
