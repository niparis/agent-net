package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/mcpserver"
	"github.com/niparis/agent-net/internal/protocol"
)

// A merger is one session, and ending its role ends the session: its process,
// the suite it runs through test-run, and the step it claimed (decision 0063).

// mergerFixture is a started merger for the project "garden" and the change
// whose test step it has claimed.
type mergerFixture struct {
	session string
	target  *claudeNode
	change  string
	folder  string
}

// startMergerByCTO starts the merger of "garden" on target as the CTO on
// caller does, with a fake test-run running inside it, and has it claim the
// test step of a change.
func startMergerByCTO(t *testing.T, g *testGateway, caller, target *claudeNode) mergerFixture {
	t.Helper()
	repo := newRepo(t, "garden")
	target.register(t, repo)
	trustClaudeFolder(t, repo)
	t.Setenv("AGENT_NET_CLAUDE_SESSIONS_DIR", target.sessions)
	// The fake test-run reaches this machine's daemon the way the real one
	// does, through AGENT_NET_SOCKET.
	t.Setenv("AGENT_NET_SOCKET", target.sock)
	t.Setenv(envFakeClaudeTestRun, "1")
	args, _ := json.Marshal(map[string]any{"action": "merger_start", "project": "garden", "node_id": target.d.NodeID()})
	started := ctoStartNow(t, caller.d, "session_change", args)
	t.Cleanup(func() {
		raw, _ := os.ReadFile(filepath.Join(started.Path, "fake-claude.json"))
		var rec fakeClaudeRecord
		if json.Unmarshal(raw, &rec) == nil && rec.Pgid > 1 {
			syscall.Kill(-rec.Pgid, syscall.SIGKILL)
		}
	})
	eventually(t, "merger registration", func() bool {
		var err error
		started, err = caller.d.sessionStartGet(context.Background(), started.ID)
		if err != nil {
			t.Fatal(err)
		}
		if started.Status == "failed" {
			t.Fatalf("start=%+v", started)
		}
		return started.Status == "started"
	})
	m := mergerFixture{session: started.SessionID, target: target, folder: started.Path}
	m.change = submitAcceptedChange(t, g, target, repo)
	claim := protocol.StepClaimRequest{SessionID: m.session, ChangeID: m.change, StepRef: protocol.StepRef{Step: protocol.StepTest}, Commit: fixtureHead}
	if _, err := g.gw.Store().ClaimStep(target.d.NodeID(), claim); err != nil {
		t.Fatal(err)
	}
	if got := testStepState(t, g, m.change); got != protocol.StepStateRunning {
		t.Fatalf("setup: the test step is %q, want running", got)
	}
	return m
}

const fixtureHead = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// submitAcceptedChange puts a change of "garden" through submit and accept, so
// its test step is the merger's to claim.
func submitAcceptedChange(t *testing.T, g *testGateway, n *claudeNode, repo string) string {
	t.Helper()
	store := g.gw.Store()
	info := func(native string, worker *protocol.WorkerInfo) protocol.SessionInfo {
		return protocol.SessionInfo{Harness: "claude", NativeID: native, Model: "claude-opus-5-5", Worker: worker,
			Repo: protocol.RepoInfo{Root: repo, Project: "garden"}}
	}
	caller, err := store.UpsertSession(n.d.NodeID(), info("change-caller", nil))
	if err != nil {
		t.Fatal(err)
	}
	worker, err := store.UpsertSession(n.d.NodeID(), info("change-worker", &protocol.WorkerInfo{ID: "w_1", Owner: caller}))
	if err != nil {
		t.Fatal(err)
	}
	res, err := store.SubmitChange(n.d.NodeID(), protocol.ChangeSubmitRequest{SessionID: caller, Project: "garden", Branch: "feature/x", TargetBranch: "main",
		BaseCommit: strings.Repeat("0", 40), HeadCommit: fixtureHead, Title: "Fix it",
		Origin: protocol.ChangeOrigin{Kind: protocol.OriginWorker, WorkerID: "w_1", SessionID: worker}})
	if err != nil {
		t.Fatal(err)
	}
	id := res.Change.Change.ID
	accept := protocol.StepReportRequest{SessionID: caller, ChangeID: id, StepRef: protocol.StepRef{Step: protocol.StepAccept}, Result: protocol.StepResultPass, Commit: fixtureHead}
	if _, err := store.ReportStep(n.d.NodeID(), accept); err != nil {
		t.Fatal(err)
	}
	return id
}

func testStepState(t *testing.T, g *testGateway, change string) string {
	t.Helper()
	view, err := g.gw.Store().GetChange(change)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range view.Steps {
		if st.Step == protocol.StepTest && !st.AfterMerge {
			return st.State
		}
	}
	t.Fatalf("change %s has no test step", change)
	return ""
}

// assertMergerEnded checks what ending a merger must leave: its session
// stopped and offline, its test-run and the suite gone, the slot free and the
// step it claimed ready for the next merger.
func assertMergerEnded(t *testing.T, g *testGateway, m mergerFixture) {
	t.Helper()
	var suite fakeSuiteRecord
	readRecord(t, m.folder, "fake-suite.json", &suite)
	eventually(t, "the merger's session ends", func() bool {
		a, ok, err := g.gw.Store().Agent(m.session)
		return err == nil && ok && !a.Online
	})
	eventually(t, "the merger's suite is killed with it", func() bool {
		_, runLive := procToken(suite.RunPid)
		_, suiteLive := procToken(suite.SuitePid)
		return !runLive && !suiteLive
	})
	eventually(t, "the suite frees the machine's test slot", func() bool { return !testSlotHeld(m.target.d) })
	if got := testStepState(t, g, m.change); got != protocol.StepStateReady {
		t.Fatalf("the test step the merger claimed is %q, want ready", got)
	}
}

// A Codex merger takes the role as a Claude one does: it ends the Claude merger
// it replaces, and the graph records the CTO who asked.
func TestCodexMergerStartEndsTheClaudeMergerItReplaces(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	g := startGateway(t, t.TempDir(), "")
	shared := startFakeShared(t)
	bins := fakeBin(t, "codex")
	node := startClaudeNodeWith(t, g, shortSet, func(c *Config) {
		previous := c.ListModels
		c.ListModels = func(ctx context.Context, name string) ([]string, error) {
			if name == "codex" {
				return []string{"gpt-fake"}, nil
			}
			return previous(ctx, name)
		}
		c.HarnessPaths["codex"] = bins["codex"]
		c.CodexHome = shared.home
		c.CodexInterval = 20 * time.Millisecond
	})
	// The CTO's session writes the first message.
	if err := node.d.registerCTOSession(context.Background()); err != nil {
		t.Fatal(err)
	}
	node.d.hmu.Lock()
	node.d.installed = append(node.d.installed, protocol.HarnessInfo{Name: "codex", Path: bins["codex"], SignedIn: "yes"})
	node.d.hmu.Unlock()
	old := startMergerByCTO(t, g, node, node)
	before, err := g.gw.Store().EdgeHistory("garden", 1)
	if err != nil || len(before) != 1 {
		t.Fatalf("edge history: %+v %v", before, err)
	}

	args, _ := json.Marshal(map[string]any{"action": "merger_start", "project": "garden", "node_id": node.d.NodeID(), "harness": "codex", "model": "gpt-fake"})
	if err := mcpserver.ValidateCTOActionSchema("session_change", args); err != nil {
		t.Fatal(err)
	}
	next := ctoStartNow(t, node.d, "session_change", args)
	if next.Status != "started" {
		t.Fatalf("start=%+v", next)
	}
	assertMergerEnded(t, g, old)
	if a, ok, err := g.gw.Store().Agent(next.SessionID); err != nil || !ok || a.Harness != "codex" || a.Type != "merger" {
		t.Fatalf("the Codex session is not the merger: %+v ok=%v err=%v", a, ok, err)
	}
	after, err := g.gw.Store().EdgeHistory("garden", 1)
	if err != nil || len(after) != 1 || after[0].ID == before[0].ID || after[0].By != "cto" {
		t.Fatalf("the role change is recorded as %+v %v, want by cto", after, err)
	}
}

// merger_stop says when it cannot tell whether the old merger still runs. It
// used to answer ok.
func TestMergerStopReportsAnOldMergerItCannotRead(t *testing.T) {
	var asked []protocol.RolePickRequest
	d := mergerPickDaemon(t, &asked)
	projects := d.cfg.testGatewayCall
	unread := errors.New("gateway is gone")
	d.cfg.testGatewayCall = func(ctx context.Context, typ string, params any) (json.RawMessage, bool, error) {
		switch typ {
		case "merger.set":
			return json.RawMessage(`{"ok":true,"previous_session":"s_old"}`), true, nil
		case "query.agent":
			return nil, true, unread
		}
		return projects(ctx, typ, params)
	}
	ctx := context.WithValue(context.Background(), ctoActorKey{}, "cto")
	_, err := d.executeCTOAction(ctx, "merger_stop", json.RawMessage(`{"project":"garden"}`))
	if !errors.Is(err, unread) || !strings.Contains(err.Error(), "s_old") {
		t.Fatalf("err = %v, want the read error and the old session", err)
	}
}

// merger_stop ends the merger: the session stops, its suite dies and its claim
// goes back to the queue. It used to clear the role and leave the session
// online and testing.
func TestMergerStopEndsTheMerger(t *testing.T) {
	for _, remote := range []bool{false, true} {
		t.Run(map[bool]string{false: "local", true: "remote"}[remote], func(t *testing.T) {
			g := startGateway(t, t.TempDir(), "")
			caller := startClaudeNode(t, g, shortSet)
			target := caller
			if remote {
				target = startClaudeNode(t, g, shortSet)
			}
			m := startMergerByCTO(t, g, caller, target)
			var suite fakeSuiteRecord
			readRecord(t, m.folder, "fake-suite.json", &suite)
			eventually(t, "the suite holds the test slot", func() bool { return testSlotHeld(target.d) })

			args, _ := json.Marshal(map[string]any{"action": "merger_stop", "project": "garden", "node_id": target.d.NodeID()})
			if _, err := ctoRunNow(context.Background(), caller.d, "session_change", args); err != nil {
				t.Fatal(err)
			}
			assertMergerEnded(t, g, m)
		})
	}
}

// A second merger_start for a project that has a merger ends the old one the
// same way, so two mergers never work one queue.
func TestMergerStartEndsTheMergerItReplaces(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	node := startClaudeNode(t, g, shortSet)
	old := startMergerByCTO(t, g, node, node)

	t.Setenv(envFakeClaudeTestRun, "")
	args, _ := json.Marshal(map[string]any{"action": "merger_start", "project": "garden", "node_id": node.d.NodeID()})
	next := ctoStartNow(t, node.d, "session_change", args)
	t.Cleanup(func() {
		raw, _ := os.ReadFile(filepath.Join(next.Path, "fake-claude.json"))
		var rec fakeClaudeRecord
		if json.Unmarshal(raw, &rec) == nil && rec.Pgid > 1 {
			syscall.Kill(-rec.Pgid, syscall.SIGKILL)
		}
	})
	eventually(t, "the new merger starts", func() bool {
		var err error
		next, err = node.d.sessionStartGet(context.Background(), next.ID)
		if err != nil {
			t.Fatal(err)
		}
		if next.Status == "failed" {
			t.Fatalf("start=%+v", next)
		}
		return next.Status == "started"
	})
	if next.SessionID == old.session {
		t.Fatal("the second start reused the first merger's session")
	}
	assertMergerEnded(t, g, old)
	if a, ok, err := g.gw.Store().Agent(next.SessionID); err != nil || !ok || a.Type != "merger" || !a.Online {
		t.Fatalf("the new merger is not the live merger: %+v ok=%v err=%v", a, ok, err)
	}
}
