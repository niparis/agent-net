package daemon

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/testsock"
)

// One conformance suite for every harness adapter. Each behaviour the CTO
// named is one test, and every harness is a subtest of it, so a failure names
// the harness and the behaviour. A harness that has no such behaviour says so
// with t.Skip and a one-line reason. A behaviour that fails today because the
// code has a real gap is skipped as a known gap, so CI stays green and the
// skips are the work list for step 1b.
//
// The suite starts real owner sessions through session_start, sends first
// messages, resumes, wakes, ends harness processes, and asks the gateway what
// it sees. It reuses the fakes in this package and touches only temp folders.

const (
	confFirstMessage = "Inspect this project and report."
	confWakeMessage  = "Wake up and report."
)

// confHarness is one harness in the suite.
type confHarness struct {
	name  string
	setup func(t *testing.T) *confFixture
}

// confFixture is one running daemon and gateway for one harness.
type confFixture struct {
	harness  string
	g        *testGateway
	n        *workerNode
	claude   *claudeNode
	sessions string
	shared   *fakeShared
	opencode *confOpenCode
	repo     string
	herdrLog string
	bins     map[string]string
	agyProcs *confAgyProcs
}

// confSession is one started or seeded session.
type confSession struct {
	id, native string
	push       protocol.Message
	client     *localClient
	cmd        *exec.Cmd
}

func conformanceHarnesses() []confHarness {
	return []confHarness{
		{"claude", func(t *testing.T) *confFixture { return newConfFixture(t, "claude") }},
		{"codex", func(t *testing.T) *confFixture { return newConfFixture(t, "codex") }},
		{"opencode", func(t *testing.T) *confFixture { return newConfFixture(t, "opencode") }},
		{"pi", func(t *testing.T) *confFixture { return newConfFixture(t, "pi") }},
		{"agy", func(t *testing.T) *confFixture { return newConfFixture(t, "agy") }},
	}
}

func newConfFixture(t *testing.T, harness string) *confFixture {
	t.Helper()
	f := &confFixture{harness: harness, g: startGateway(t, t.TempDir(), "")}
	switch harness {
	case "claude":
		f.claude = startClaudeNode(t, f.g, shortSet)
		f.n = f.claude.workerNode
		f.sessions = f.claude.sessions
		t.Setenv(envFakeClaudeTranscribe, "1")
		// A wake reads the listing of Claude's background records.
		t.Setenv("FAKE_CLAUDE_AGENTS_FILE", filepath.Join(t.TempDir(), "agents.json"))
		t.Setenv("FAKE_CLAUDE_AGENTS_LOG", filepath.Join(t.TempDir(), "agents.log"))
	case "codex":
		f.shared = startFakeShared(t)
		f.bins = fakeBin(t, "codex")
		f.n = startWorkerNode(t, f.g, shortSet, func(c *Config) {
			c.HarnessPaths = f.bins
			c.CodexHome = f.shared.home
			c.CodexInterval = 20 * time.Millisecond
		})
	case "opencode":
		state := t.TempDir()
		t.Setenv("XDG_STATE_HOME", state)
		f.bins = fakeBin(t, "opencode")
		f.n = startWorkerNode(t, f.g, shortSet, func(c *Config) { c.HarnessPaths = f.bins })
		f.opencode = newConfOpenCode(t, f.n)
		writeOwnerOpenCodeService(t, state, f.opencode.server.URL)
	case "pi":
		_, f.herdrLog = fakeOpenHerdr(t)
		f.bins = fakeBin(t, "pi")
		f.n = startWorkerNode(t, f.g, shortSet, func(c *Config) { c.HarnessPaths = f.bins })
	case "agy":
		_, f.herdrLog = fakeOpenHerdr(t)
		f.bins = fakeBin(t, "agy")
		f.agyProcs = confFakeAgyProcs(t)
		f.n = startWorkerNode(t, f.g, shortSet, func(c *Config) {
			c.HarnessPaths = f.bins
			c.AgySummaries = fakeAgySummaries(t)
		})
	}
	f.repo = newRepo(t, "shop")
	f.n.register(t, f.repo)
	if harness == "claude" {
		trustClaudeFolder(t, f.repo)
	}
	return f
}

// confStart starts an owner session in the fixture's repo. first is its first
// message, or empty. It waits until the gateway holds the session.
func confStart(t *testing.T, f *confFixture, first string) confSession {
	t.Helper()
	req := protocol.SessionStartRequest{Project: f.repo, Harness: f.harness, FirstMessage: first, FirstMessageByOwner: first != ""}
	var r protocol.StartedSession
	mustJSON(t, f.n.cli.mustCall("session_start", req), &r)
	if r.ID == "" {
		t.Fatal("session_start answered with no start ID")
	}
	s := confSession{id: r.SessionID, native: r.NativeID}
	switch f.harness {
	case "claude":
		t.Cleanup(func() { killFakeClaude(t, f.repo) })
	case "pi":
		s.client, s.id = helloPi(t, f.n.node, r.NativeID, f.repo, true)
		if first != "" {
			s.push = s.client.nextPush()
		}
	case "agy":
		cmd := fakeInteractiveAgy(t, f.repo, []string{AgyStartEnv + "=" + r.ID})
		s.cmd = cmd
		agyHookFrom(t, f.n, cmd.Process.Pid, f.repo, "conv-conformance", "SessionStart", r.ID)
	}
	if r.Status != "started" || r.SessionID == "" {
		r = waitConfStart(t, f, r.ID)
	}
	s.id, s.native = r.SessionID, r.NativeID
	if s.id == "" {
		t.Fatalf("%s start gave no session ID: %+v", f.harness, r)
	}
	if f.harness == "opencode" {
		s.client = f.opencode.pluginOf(s.native)
	}
	confWaitOnline(t, f, s.id)
	return s
}

// waitConfStart waits for the start to finish and returns its record.
func waitConfStart(t *testing.T, f *confFixture, startID string) protocol.StartedSession {
	t.Helper()
	var r protocol.StartedSession
	eventually(t, "the "+f.harness+" start finishes", func() bool {
		mustJSON(t, f.n.cli.mustCall("session_start_get", protocol.SessionStartQuery{ID: startID}), &r)
		if r.Status == "failed" {
			t.Fatalf("%s start failed: %+v", f.harness, r)
		}
		return r.Status == "started" && r.SessionID != ""
	})
	return r
}

func confOnline(t *testing.T, f *confFixture, sessionID string) bool {
	t.Helper()
	a, ok, err := f.g.gw.Store().Agent(sessionID)
	if err != nil {
		t.Fatal(err)
	}
	return ok && a.Online
}

func confWaitOnline(t *testing.T, f *confFixture, sessionID string) {
	t.Helper()
	eventually(t, "the "+f.harness+" session is online", func() bool { return confOnline(t, f, sessionID) })
}

func confWaitOffline(t *testing.T, f *confFixture, sessionID string) {
	t.Helper()
	eventually(t, "the "+f.harness+" session is offline", func() bool { return !confOnline(t, f, sessionID) })
}

func confStartAgy(t *testing.T, f *confFixture, native string) confSession {
	t.Helper()
	cmd := confFakeAgy(t, f.repo)
	f.agyProcs.set(map[int]string{cmd.Process.Pid: native})
	setAgyFolderRead(t, func(int) string {
		if _, err := os.Stat(f.repo); err != nil {
			return f.repo + ".away"
		}
		return f.repo
	})
	agyHookFrom(t, f.n, cmd.Process.Pid, f.repo, native, "SessionStart", "")
	a := f.n.d.adapters["agy"].(*agyAdapter)
	a.refresh()
	s := confSession{native: native, cmd: cmd}
	eventually(t, "the agy session is registered", func() bool {
		s.id = f.n.d.SessionID("agy", native)
		return s.id != "" && confOnline(t, f, s.id)
	})
	return s
}

func confFakeAgy(t *testing.T, cwd string) *exec.Cmd {
	t.Helper()
	// See startFakeAgy for the ':'.
	cmd := exec.Command("bash", "-c", `exec -a agy "$1" -c 'cat; :'`, "bash", fakeAgyExecutable(t))
	cmd.Dir = cwd
	cmd.Env = os.Environ()
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = in.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd
}

// confAgyProcs is the process table one fixture's daemon reads. Until a test
// sets it, the reads are the real ones.
type confAgyProcs struct {
	mu            sync.Mutex
	conversations map[int]string // conversation ID by agy pid
}

func (p *confAgyProcs) set(conversations map[int]string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.conversations = conversations
}

func (p *confAgyProcs) table() map[int]string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.conversations
}

// confFakeAgyProcs replaces the process reads with the table's. Call it before
// the daemon starts: the adapter's goroutine reads these package variables
// without a lock, and cleanups run last first, so they are written only while
// no daemon runs.
func confFakeAgyProcs(t *testing.T) *confAgyProcs {
	t.Helper()
	p := &confAgyProcs{}
	oldProcesses := *agyProcesses.Load()
	oldName, oldAgyArgs, oldArgs := agyProcessName, agyProcessArgs, processArgs
	list := func() []int {
		conversations := p.table()
		if conversations == nil {
			return oldProcesses()
		}
		return slices.Collect(maps.Keys(conversations))
	}
	agyProcesses.Store(&list)
	agyProcessName = func(pid int) string {
		conversations := p.table()
		switch {
		case conversations == nil:
			return oldName(pid)
		case conversations[pid] != "":
			return "agy"
		}
		return ""
	}
	fake := func(real func(int) []string) func(int) []string {
		return func(pid int) []string {
			conversations := p.table()
			switch {
			case conversations == nil:
				return real(pid)
			case conversations[pid] != "":
				return []string{"agy", "--conversation", conversations[pid]}
			}
			return nil
		}
	}
	agyProcessArgs, processArgs = fake(oldAgyArgs), fake(oldArgs)
	t.Cleanup(func() {
		agyProcesses.Store(&oldProcesses)
		agyProcessName, agyProcessArgs, processArgs = oldName, oldAgyArgs, oldArgs
	})
	return p
}

// confEndProcess ends the harness process without agent-net stopping it.
func confEndProcess(t *testing.T, f *confFixture, s confSession) {
	t.Helper()
	switch f.harness {
	case "claude":
		killFakeClaude(t, f.repo)
	case "codex":
		// The app server belongs to Codex, not to agent-net. Its thread
		// disappearing is the session ending without an agent-net stop.
		f.shared.remove(s.native)
	case "opencode":
		f.opencode.kick(s.native)
	case "pi":
		if s.client == nil {
			t.Fatal("the plugin connection is missing")
		}
		_ = s.client.c.Close()
	case "agy":
		if s.cmd == nil || s.cmd.Process == nil {
			t.Fatal("the agy process is missing")
		}
		_ = s.cmd.Process.Kill()
		_ = s.cmd.Wait()
		f.n.d.adapters["agy"].(*agyAdapter).refresh()
	}
}

// TestHarnessConformanceStart checks that every harness starts a lasting
// owner session that the gateway shows online.
func TestHarnessConformanceStart(t *testing.T) {
	testsock.Skip(t)
	for _, h := range conformanceHarnesses() {
		h := h
		t.Run(h.name, func(t *testing.T) {
			f := h.setup(t)
			s := confStart(t, f, "")
			a, ok, err := f.g.gw.Store().Agent(s.id)
			if err != nil || !ok {
				t.Fatalf("the started session is not at the gateway: %v %v", ok, err)
			}
			if a.Worker != nil || a.Harness != h.name || a.NativeID != s.native {
				t.Fatalf("the started session is not a lasting %s session: %+v", h.name, a)
			}
			if !a.Online {
				t.Fatalf("the started session is offline: %+v", a)
			}
		})
	}
}

// TestHarnessConformanceFirstMessage checks that the first message of a start
// reaches the session at birth, in every harness.
func TestHarnessConformanceFirstMessage(t *testing.T) {
	testsock.Skip(t)
	for _, h := range conformanceHarnesses() {
		h := h
		t.Run(h.name, func(t *testing.T) {
			f := h.setup(t)
			s := confStart(t, f, confFirstMessage)
			switch h.name {
			case "claude":
				// Claude records a command line prompt as typed by a human. The
				// fake writes the same user turn.
				path := filepath.Join(filepath.Dir(f.sessions), "projects", ClaudeTranscriptDir(f.repo), s.native+".jsonl")
				eventually(t, "the first message is in the Claude transcript", func() bool {
					raw, err := os.ReadFile(path)
					return err == nil && strings.Contains(string(raw), confFirstMessage)
				})
			case "codex":
				eventually(t, "the first message is queued on the Codex thread", func() bool {
					for _, q := range f.shared.queue() {
						if q.Thread == s.native && strings.Contains(q.Text, confFirstMessage) {
							return true
						}
					}
					return false
				})
			case "opencode":
				eventually(t, "the first message reaches the OpenCode session", func() bool {
					return f.opencode.hasPrompt(confFirstMessage)
				})
			case "pi":
				if s.push.Body != confFirstMessage {
					t.Fatalf("the first message to the Pi session is %q, want %q", s.push.Body, confFirstMessage)
				}
			case "agy":
				requireAgyPrompt(t, f.herdrLog, f.bins["agy"], confFirstMessage)
			}
		})
	}
}

// TestHarnessConformanceResume checks that an offline lasting session comes
// back on its own conversation, in every harness.
func TestHarnessConformanceResume(t *testing.T) {
	testsock.Skip(t)
	for _, h := range conformanceHarnesses() {
		h := h
		t.Run(h.name, func(t *testing.T) {
			f := h.setup(t)
			s := confSeedOffline(t, f)
			confResume(t, f, s)
		})
	}
}

// confSeedOffline puts an offline lasting session of the fixture's harness in
// the gateway.
func confSeedOffline(t *testing.T, f *confFixture) confSession {
	t.Helper()
	native := "conf-" + f.harness + "-resume"
	if f.harness == "claude" {
		native = "44444444-0000-4000-8000-000000000000"
		seedClaudeSessionFile(t, f.sessions, fakeClaudeProcess(t), native, f.repo, "exited")
	} else {
		id, err := f.g.gw.Store().UpsertSession(f.n.d.NodeID(), protocol.SessionInfo{Harness: f.harness, NativeID: native, Cwd: f.repo, Name: "shop"})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.g.gw.Store().SetSessionOffline(f.n.d.NodeID(), id); err != nil {
			t.Fatal(err)
		}
	}
	var id string
	eventually(t, "the offline session is at the gateway", func() bool {
		list, err := f.g.gw.Store().Agents(protocol.QueryAgents{Harness: f.harness})
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range list {
			if a.NativeID == native {
				id = a.SessionID
				return !a.Online
			}
		}
		return false
	})
	return confSession{id: id, native: native}
}

// confResume resumes an offline session through session_resume and checks it
// is online again on the same native conversation.
func confResume(t *testing.T, f *confFixture, s confSession) {
	t.Helper()
	var r protocol.StartedSession
	raw, err := f.n.cli.call("session_resume", map[string]string{"session_id": s.id})
	if err != nil {
		t.Fatalf("%s resume: %v", f.harness, err)
	}
	mustJSON(t, raw, &r)
	switch f.harness {
	case "claude":
		t.Cleanup(func() { killFakeClaude(t, f.repo) })
	case "opencode":
		helloOpenCode(t, f.n.node, s.native, f.repo)
	case "pi":
		helloPi(t, f.n.node, s.native, f.repo, true)
	case "agy":
		cmd := fakeInteractiveAgy(t, f.repo, nil)
		agyHookFrom(t, f.n, cmd.Process.Pid, f.repo, s.native, "SessionStart", "")
	}
	if r.Status != "started" || r.SessionID == "" {
		r = waitConfStart(t, f, r.ID)
	}
	if r.NativeID != s.native || r.SessionID != s.id {
		t.Fatalf("%s resumed %s/%s, want %s/%s", f.harness, r.SessionID, r.NativeID, s.id, s.native)
	}
	confWaitOnline(t, f, s.id)
}

// TestHarnessConformanceWake checks that a message wakes an offline lasting
// session on the harnesses agent-net can wake.
func TestHarnessConformanceWake(t *testing.T) {
	testsock.Skip(t)
	t.Run("claude", func(t *testing.T) {
		r := newWakeRig(t, "done")
		r.send(t, confWakeMessage)
		eventually(t, "the Claude session takes the message", func() bool {
			return len(r.c.adapter.deliveredTo(r.id)) == 1
		})
		confWaitOnline(t, &confFixture{harness: "claude", g: r.g}, r.id)
	})
	t.Run("codex", func(t *testing.T) {
		g := startGateway(t, t.TempDir(), "")
		f := startFakeShared(t)
		n := codexNode(t, g, f)
		sender, _ := helloPi(t, n, "np", "/work/pi", true)
		id, _ := offlineOwnerSession(t, g, n, "codex", "conf-codex-wake", protocol.AutonomyWake)
		sendResult(t, sender.mustCall("send", map[string]any{"to": id, "body": confWakeMessage}))
		eventually(t, "the Codex thread is resumed", func() bool {
			for _, q := range f.queue() {
				if q.Thread == "conf-codex-wake" && strings.Contains(q.Text, confWakeMessage) {
					return true
				}
			}
			return false
		})
		eventually(t, "the Codex session is online", func() bool {
			a, _, err := g.gw.Store().Agent(id)
			return err == nil && a.Online
		})
	})
	t.Run("opencode", func(t *testing.T) {
		n, sender, id, _, plugin := openCodeWakeRig(t, protocol.AutonomyWake)
		sendResult(t, sender.mustCall("send", map[string]any{"to": id, "body": confWakeMessage}))
		// The gateway shows the session online before the plugin has its hello
		// reply. plugin() returns only after that reply, so the test does not
		// end while the fake service still waits for it.
		eventually(t, "the OpenCode plugin registers", func() bool { return plugin() != nil })
		select {
		case push := <-plugin().Pushes:
			if push.Body != confWakeMessage {
				t.Fatalf("the woken OpenCode session got %q, want %q", push.Body, confWakeMessage)
			}
		case <-time.After(scaled(20 * time.Second)):
			t.Fatal("the woken OpenCode session did not take the message")
		}
		eventually(t, "the OpenCode session is online", func() bool {
			a := n.agentOf(t, id)
			return a != nil && a.Online
		})
	})
	t.Run("pi", func(t *testing.T) {
		t.Skip("not applicable: Pi cannot be woken (protocol.WakeHarness is false), so a message waits")
	})
	t.Run("agy", func(t *testing.T) {
		t.Skip("not applicable: agy cannot be woken (protocol.WakeHarness is false), so a message waits")
	})
}

// TestHarnessConformanceGone checks that a harness process that ends without
// agent-net stopping it takes its session offline.
func TestHarnessConformanceGone(t *testing.T) {
	testsock.Skip(t)
	for _, h := range conformanceHarnesses() {
		h := h
		t.Run(h.name, func(t *testing.T) {
			f := h.setup(t)
			s := confStart(t, f, "")
			confEndProcess(t, f, s)
			confWaitOffline(t, f, s.id)
		})
	}
}

// TestHarnessConformanceAgyPresence checks the agy presence rules that are
// easy to lose when discovery misses a live process.
func TestHarnessConformanceAgyPresence(t *testing.T) {
	testsock.Skip(t)
	t.Run("skipped refresh", func(t *testing.T) {
		f := newConfFixture(t, "agy")
		s := confStartAgy(t, f, "conv-conformance")
		a := f.n.d.adapters["agy"].(*agyAdapter)
		a.refresh()
		skipped := func() {
			t.Helper()
			if a.has(s.native, s.cmd.Process.Pid) {
				t.Fatal("refresh did not skip the agy process")
			}
			// The agy process still runs, so the session stays online.
			if got := f.n.d.SessionID("agy", s.native); got != s.id {
				t.Fatalf("a skipped refresh dropped the conversation from session %s", s.id)
			}
			if !confOnline(t, f, s.id) {
				t.Fatalf("a skipped refresh took session %s offline while its agy process lives", s.id)
			}
		}
		awayFor(t, f.repo, func() {
			a.refresh()
			skipped()
			// A second pass that skips too must not forget what the first kept.
			a.refresh()
			skipped()
		})
		a.refresh()
		if got := f.n.d.SessionID("agy", s.native); got != s.id {
			t.Fatalf("after a skipped refresh the conversation is session %s, want %s", got, s.id)
		}
	})
	// The session kept through a skipped pass goes offline with its process,
	// not later and not never.
	t.Run("skipped refresh then process ends", func(t *testing.T) {
		f := newConfFixture(t, "agy")
		s := confStartAgy(t, f, "conv-conformance")
		a := f.n.d.adapters["agy"].(*agyAdapter)
		a.refresh()
		awayFor(t, f.repo, func() { a.refresh() })
		if !confOnline(t, f, s.id) {
			t.Fatalf("a skipped refresh took session %s offline", s.id)
		}
		confEndProcess(t, f, s)
		confWaitOffline(t, f, s.id)
	})
	t.Run("daemon restart", func(t *testing.T) {
		f := newConfFixture(t, "agy")
		s := confStartAgy(t, f, "conv-conformance")
		f.n.restart()
		confWaitOnline(t, f, s.id)
		a, ok, err := f.g.gw.Store().Agent(s.id)
		if err != nil || !ok || a.Harness != "agy" || a.NativeID != s.native {
			t.Fatalf("the restarted daemon did not restore %s as the same agy conversation: %+v %v", s.id, a, err)
		}
	})
	t.Run("duplicate process warning", func(t *testing.T) {
		f := newConfFixture(t, "agy")
		s := confStartAgy(t, f, "conv-conformance")
		firstPID := s.cmd.Process.Pid
		a := f.n.d.adapters["agy"].(*agyAdapter)
		a.refresh()
		second := confFakeAgy(t, f.repo)
		f.agyProcs.set(map[int]string{firstPID: s.native, second.Process.Pid: s.native})
		agyHookFrom(t, f.n, second.Process.Pid, f.repo, s.native, "SessionStart", "")
		a.refresh()
		eventually(t, "the duplicate agy process warning", func() bool {
			view, ok, err := f.g.gw.Store().Agent(s.id)
			return err == nil && ok && view.SessionID == s.id && strings.Contains(view.Warning, itoa(firstPID)) && strings.Contains(view.Warning, itoa(second.Process.Pid))
		})
	})
}

// TestHarnessConformanceSubagent checks that a subagent conversation never
// replaces its main session on the harnesses that report subagents.
func TestHarnessConformanceSubagent(t *testing.T) {
	testsock.Skip(t)
	t.Run("codex", func(t *testing.T) {
		g := startGateway(t, t.TempDir(), "")
		f := startFakeShared(t)
		f.set(fakeThread{ID: "conf-parent", Cwd: "/work/shop", Status: "idle", Source: "cli"})
		n := codexNode(t, g, f)
		cli := cliClient(t, n)
		var mainID string
		eventually(t, "the main thread is a session", func() bool {
			a, ok := codexAgents(t, cli)["/work/shop"]
			mainID = a.SessionID
			return ok && mainID != ""
		})
		f.mu.Lock()
		reads := f.reads
		f.mu.Unlock()
		f.set(fakeThread{ID: "conf-child", Cwd: "/work/shop", Status: "idle", Source: "cli", Parent: "conf-parent"})
		eventually(t, "discovery runs after the subagent appears", func() bool {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.reads > reads
		})
		if got := n.d.SessionID("codex", "conf-child"); got != "" {
			t.Fatalf("the Codex subagent registered as session %s", got)
		}
		a, _, err := g.gw.Store().Agent(mainID)
		if err != nil || !a.Online {
			t.Fatalf("the main Codex session is not online: %+v %v", a, err)
		}
	})
	t.Run("agy", func(t *testing.T) {
		r := startAgySubagentRig(t)
		r.row(t, "conf-parent", "", 0)
		r.hook(t, "conf-parent", "SessionStart")
		r.a.refresh()
		if !r.a.has("conf-parent", r.cmd.Process.Pid) {
			t.Fatal("the main agy conversation was not registered")
		}
		r.row(t, "conf-child", "conf-parent", 1)
		r.hook(t, "conf-child", "SessionStart")
		r.pass()
		r.pass()
		if r.a.has("conf-child", r.cmd.Process.Pid) || r.registered("conf-child") {
			t.Fatal("the agy subagent was registered as a main session")
		}
		if !r.a.has("conf-parent", r.cmd.Process.Pid) {
			t.Fatal("the main agy conversation was replaced by its subagent")
		}
	})
	t.Run("claude", func(t *testing.T) {
		t.Skip("not applicable: Claude Code subagents are not agent-net sessions")
	})
	t.Run("opencode", func(t *testing.T) {
		t.Skip("not applicable: the OpenCode plugin never registers a child session, so the daemon has no subagent to filter")
	})
	t.Run("pi", func(t *testing.T) {
		t.Skip("not applicable: Pi has no subagent session that registers with agent-net")
	})
}

// TestHarnessConformancePermanentRestart checks that a lasting session whose
// process ends comes back while its lead is online. The owner's rule: "since
// it is a permanent session, as long as its lead does not sleep it should
// show".
func TestHarnessConformancePermanentRestart(t *testing.T) {
	testsock.Skip(t)
	for _, h := range conformanceHarnesses() {
		h := h
		t.Run(h.name, func(t *testing.T) {
			switch h.name {
			case "pi", "agy":
				t.Skip("not applicable: " + h.name + " cannot be woken, so agent-net cannot restart it")
			}
			f := h.setup(t)
			setWakeAutonomy(t, f.n.cli, "shop", protocol.AutonomyWake)
			lead, s := confLeadAndMember(t, f)
			if h.name == "claude" {
				// Claude's wake reads the listing of background records, and
				// wants the lost job listed as done.
				confClaudeRetiredRecord(t, f, s)
			}
			confEndProcess(t, f, s)
			eventually(t, "the lost "+h.name+" member is resumed while its lead is online", func() bool {
				return confOnline(t, f, s.id) && confRestarted(t, f, s) && confOnline(t, f, lead.id)
			})
		})
	}
}

// TestHarnessConformanceStopped checks that a session the owner stopped through
// agent-net does not come back on its own. A stop is not a loss.
func TestHarnessConformanceStopped(t *testing.T) {
	testsock.Skip(t)
	t.Run("claude", func(t *testing.T) {
		f := newConfFixture(t, "claude")
		setWakeAutonomy(t, f.n.cli, "shop", protocol.AutonomyWake)
		_, s := confLeadAndMember(t, f)
		if _, err := f.n.cli.call("session_stop", map[string]string{"session_id": s.id}); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the gateway holds the stop", func() bool {
			return f.g.gw.Store().WakeBlocked(s.id) && !confOnline(t, f, s.id)
		})
		if rec, err := claudeRecord(f.repo); err == nil && argValue(rec.Args, "--resume") == s.native {
			t.Fatal("the stopped Claude session was resumed")
		}
	})
	t.Run("opencode", func(t *testing.T) {
		f := newConfFixture(t, "opencode")
		setWakeAutonomy(t, f.n.cli, "shop", protocol.AutonomyWake)
		_, s := confLeadAndMember(t, f)
		if _, err := f.n.cli.call("session_stop", map[string]string{"session_id": s.id}); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the gateway holds the stop", func() bool {
			return f.g.gw.Store().WakeBlocked(s.id) && !confOnline(t, f, s.id)
		})
		if f.opencode.pluginOf(s.native) == nil {
			t.Fatal("the stop dropped the OpenCode plugin instead of keeping the session closed")
		}
	})
	t.Run("codex", func(t *testing.T) {
		t.Skip("not applicable: a Codex thread has no process agent-net can stop; the owner closing it in Codex is a loss")
	})
	t.Run("pi", func(t *testing.T) {
		t.Skip("not applicable: Pi cannot be woken, so a stop cannot be undone by a wake")
	})
	t.Run("agy", func(t *testing.T) {
		t.Skip("not applicable: agy cannot be woken, so a stop cannot be undone by a wake")
	})
}

// confLeadAndMember starts the Repo's lead and then a member, so a lost member
// has a lead that stays online to resume it.
func confLeadAndMember(t *testing.T, f *confFixture) (lead, member confSession) {
	t.Helper()
	lead = confStart(t, f, "")
	member = confStart(t, f, "")
	return lead, member
}

// confRestarted reports the harness's own evidence that a lost conversation was
// opened again: a Claude process resumed on the same session, the Codex thread
// back on the app server after the test removed it, or a new OpenCode plugin
// after the test dropped the last one.
func confRestarted(t *testing.T, f *confFixture, s confSession) bool {
	t.Helper()
	switch f.harness {
	case "claude":
		rec, err := claudeRecord(f.repo)
		return err == nil && argValue(rec.Args, "--resume") == s.native
	case "codex":
		return f.shared.has(s.native)
	case "opencode":
		return f.opencode.pluginOf(s.native) != nil
	}
	return false
}

// confClaudeRetiredRecord lists the member as a finished background job, the
// record Claude's own wake reads.
func confClaudeRetiredRecord(t *testing.T, f *confFixture, s confSession) {
	t.Helper()
	if len(s.native) < 8 {
		t.Fatalf("the Claude session ID is too short to list: %q", s.native)
	}
	record, err := json.Marshal([]map[string]string{{"id": s.native[:8], "cwd": f.repo, "state": "done"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(os.Getenv("FAKE_CLAUDE_AGENTS_FILE"), record, 0o600); err != nil {
		t.Fatal(err)
	}
}

// claudeRecord reads the fake Claude process record of a folder without failing
// on a half-written file, so a caller can poll it.
func claudeRecord(dir string) (fakeClaudeRecord, error) {
	var rec fakeClaudeRecord
	raw, err := os.ReadFile(filepath.Join(dir, "fake-claude.json"))
	if err != nil {
		return rec, err
	}
	err = json.Unmarshal(raw, &rec)
	return rec, err
}

// confOpenCode is the owner's OpenCode service for one start: it creates a
// session, lets the plugin register it under the given daemon, and records the
// prompts it receives. It is the small part of OpenCode 2.3 that a start uses.
type confOpenCode struct {
	server *httptest.Server
	n      *node

	mu      sync.Mutex
	next    int
	prompts []string
	plugins map[string]*localClient
	dirs    map[string]string
}

func newConfOpenCode(t *testing.T, n *workerNode) *confOpenCode {
	t.Helper()
	c := &confOpenCode{n: n.node, plugins: map[string]*localClient{}, dirs: map[string]string{}}
	c.server = httptest.NewServer(http.HandlerFunc(c.serve))
	t.Cleanup(c.server.Close)
	return c
}

func (c *confOpenCode) hasPrompt(text string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, p := range c.prompts {
		if strings.Contains(p, text) {
			return true
		}
	}
	return false
}

// pluginOf returns the live plugin connection of a session, or nil.
func (c *confOpenCode) pluginOf(native string) *localClient {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.plugins[native]
}

// kick drops a session's plugin connection the way the service does when it
// stops driving that conversation: the daemon sees a loss, not an agent-net
// stop. A later location load registers the session again.
func (c *confOpenCode) kick(native string) {
	c.mu.Lock()
	lc := c.plugins[native]
	delete(c.plugins, native)
	c.mu.Unlock()
	if lc != nil {
		_ = lc.c.Close()
	}
}

// load registers the sessions of a folder again, as the real plugin does when
// the service boots that project context.
func (c *confOpenCode) load(r *http.Request) {
	dir, _ := url.QueryUnescape(r.Header.Get("x-opencode-directory"))
	c.mu.Lock()
	var natives []string
	for native, d := range c.dirs {
		if d == dir && c.plugins[native] == nil {
			natives = append(natives, native)
		}
	}
	c.mu.Unlock()
	sort.Strings(natives)
	for _, native := range natives {
		lc, _ := helloOpenCode(c.n.t, c.n, native, c.dirs[native])
		c.mu.Lock()
		c.plugins[native] = lc
		c.mu.Unlock()
	}
}

func (c *confOpenCode) serve(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := r.BasicAuth(); !ok {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch {
	case r.URL.Path == "/openapi.json":
		http.NotFound(w, r)
	case r.URL.Path == "/api/location":
		c.load(r)
		fmt.Fprint(w, `{"data":{}}`)
	case r.URL.Path == "/api/session/active":
		fmt.Fprint(w, `{"data":[]}`)
	case r.Method == "POST" && r.URL.Path == "/api/session":
		var body struct {
			Location struct{ Directory string }
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		dir := body.Location.Directory
		c.mu.Lock()
		c.next++
		native := fmt.Sprintf("ses_conf_%d", c.next)
		c.dirs[native] = dir
		c.mu.Unlock()
		lc, _ := helloOpenCode(c.n.t, c.n, native, dir)
		c.mu.Lock()
		c.plugins[native] = lc
		c.mu.Unlock()
		fmt.Fprintf(w, `{"data":{"id":%q,"location":{"directory":%q}}}`, native, dir)
	case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/prompt"):
		var body struct{ Text string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		c.mu.Lock()
		c.prompts = append(c.prompts, body.Text)
		c.mu.Unlock()
		fmt.Fprint(w, `{"data":{}}`)
	case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/api/session/"):
		native := strings.TrimPrefix(r.URL.Path, "/api/session/")
		fmt.Fprintf(w, `{"data":{"id":%q}}`, native)
	default:
		http.NotFound(w, r)
	}
}
