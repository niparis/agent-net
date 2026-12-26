package daemon

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func sharedCodexStopFixtureWithLog(t *testing.T, status string) (*node, *fakeShared, string, *syncLogBuf) {
	t.Helper()
	isolateCodexTest(t)
	f := startFakeShared(t)
	cwd := t.TempDir()
	f.set(fakeThread{ID: "stop-thread", Cwd: cwd, Name: "stop probe", Source: "appServer", Status: status})
	f.set(fakeThread{ID: "other-thread", Cwd: t.TempDir(), Source: "appServer", Status: "idle"})
	logs := &syncLogBuf{}
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "pi", cfg: func(c *Config) {
		c.Logger = log.New(logs, "", 0)
		c.CodexHome = f.home
		c.CodexInterval = time.Second
	}})
	cli := cliClient(t, n)
	eventually(t, "both shared threads online", func() bool {
		return len(codexAgents(t, cli)) == 2 && n.d.SessionID("codex", "stop-thread") != "" && n.d.SessionID("codex", "other-thread") != ""
	})
	return n, f, n.d.SessionID("codex", "stop-thread"), logs
}

func sharedCodexStopFixture(t *testing.T, status string) (*node, *fakeShared, string) {
	n, f, sid, _ := sharedCodexStopFixtureWithLog(t, status)
	return n, f, sid
}

func fakeHerdrCloseBin(t *testing.T, dir string) (bin, logFile string) {
	t.Helper()
	logFile = filepath.Join(dir, "herdr.log")
	bin = filepath.Join(dir, "herdr")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + shellQuote(logFile) + "\nprintf '{\"result\":{}}\\n'\n"
	if err := os.WriteFile(bin, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	return bin, logFile
}

func TestCodexSharedThreadStop(t *testing.T) {
	for _, status := range []string{"idle", "active"} {
		t.Run(status, func(t *testing.T) {
			n, f, sid := sharedCodexStopFixture(t, status)
			result, err := n.d.sessionStopLocal(context.Background(), sid)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(result.Note, "archived in Codex") {
				t.Fatalf("stop did not explain where the conversation is kept: %q", result.Note)
			}
			f.mu.Lock()
			kept := f.archived["stop-thread"]
			f.mu.Unlock()
			if kept == nil || kept.Name != "stop probe" || f.has("stop-thread") {
				t.Fatal("stop did not end the thread and keep its conversation")
			}
			if !f.has("other-thread") {
				t.Fatal("stop ended the other thread")
			}
			a := n.d.adapters["codex"].(*codexAdapter)
			a.mu.Lock()
			rpc := a.rpc
			a.mu.Unlock()
			raw, err := rpc.call(context.Background(), "thread/read", map[string]any{"threadId": "other-thread", "includeTurns": false})
			var read codexThreadRead
			if err != nil || json.Unmarshal(raw, &read) != nil || read.Thread.ID != "other-thread" {
				t.Fatalf("shared server or other thread stopped: %s %v", raw, err)
			}
			eventually(t, "stopped thread offline", func() bool { return n.d.SessionID("codex", "stop-thread") == "" })
		})
	}
}

func TestCodexSharedThreadStopFailureKeepsSession(t *testing.T) {
	n, f, sid := sharedCodexStopFixture(t, "idle")
	f.mu.Lock()
	f.archiveError = "archive refused by fake server"
	f.mu.Unlock()
	_, err := n.d.sessionStopLocal(context.Background(), sid)
	if err == nil || !strings.Contains(err.Error(), "archive refused by fake server") {
		t.Fatalf("want server failure, got %v", err)
	}
	if !f.has("stop-thread") {
		t.Fatal("failed stop ended the thread")
	}
	if _, stopped := n.d.ownerStoppedAt("codex", "stop-thread"); stopped {
		t.Fatal("failed stop persisted a stop mark")
	}
	ls := n.d.sessionByID(sid)
	n.d.mu.Lock()
	stopped := ls != nil && ls.ownerStopped
	n.d.mu.Unlock()
	if ls == nil {
		t.Fatal("failed stop removed the session")
	}
	if stopped {
		t.Fatal("failed stop left the session marked as stopping")
	}
}

func TestCodexStopClosesHostedHerdrPaneAndLogs(t *testing.T) {
	dir := t.TempDir()
	bin, logFile := fakeHerdrCloseBin(t, dir)
	n, _, sid, logs := sharedCodexStopFixtureWithLog(t, "idle")
	ownSock := filepath.Join(dir, "agent-net-herdr.sock")
	n.d.herdrOwnMu.Lock()
	n.d.herdrOwnSocket = ownSock
	n.d.herdrOwnMu.Unlock()
	n.d.recordHerdrPane(sid, herdrOpenedPane{bin: bin, socket: ownSock, pane: "w1:p9", tab: "w1:t9"})

	if _, err := n.d.sessionStopLocal(context.Background(), sid); err != nil {
		t.Fatal(err)
	}
	if _, ok := n.d.hostedPane(sid); ok {
		t.Fatal("hosted herdr pane record was not cleared on stop")
	}
	raw, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("herdr was not called to close the hosted pane: %v", err)
	}
	if !strings.Contains(string(raw), "pane close w1:p9") {
		t.Fatalf("herdr calls did not close pane w1:p9:\n%s", raw)
	}
	wantLog := "codex.stop session=" + sid + " native=stop-thread panes=1"
	if !strings.Contains(logs.String(), wantLog) {
		t.Fatalf("daemon log missing %q:\n%s", wantLog, logs.String())
	}
}

// A pane in the owner's own herdr must never be closed (decision 0154).
func TestCodexStopLeavesOwnersHerdrPaneAlone(t *testing.T) {
	dir := t.TempDir()
	bin, logFile := fakeHerdrCloseBin(t, dir)
	n, _, sid, logs := sharedCodexStopFixtureWithLog(t, "idle")
	ownSock := filepath.Join(dir, "agent-net-herdr.sock")
	ownerSock := filepath.Join(dir, "owner-herdr.sock")
	n.d.herdrOwnMu.Lock()
	n.d.herdrOwnSocket = ownSock
	n.d.herdrOwnMu.Unlock()
	n.d.recordHerdrPane(sid, herdrOpenedPane{bin: bin, socket: ownerSock, pane: "w1:p2", tab: "w1:t2"})

	if _, err := n.d.sessionStopLocal(context.Background(), sid); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(logFile); err == nil {
		raw, _ := os.ReadFile(logFile)
		t.Fatalf("stop touched the owner's herdr pane:\n%s", raw)
	}
	wantLog := "codex.stop session=" + sid + " native=stop-thread panes=0"
	if !strings.Contains(logs.String(), wantLog) {
		t.Fatalf("daemon log missing %q:\n%s", wantLog, logs.String())
	}
}

func TestCodexStopFailureLeavesHostedHerdrPaneAlone(t *testing.T) {
	dir := t.TempDir()
	bin, logFile := fakeHerdrCloseBin(t, dir)
	n, f, sid, _ := sharedCodexStopFixtureWithLog(t, "idle")
	f.mu.Lock()
	f.archiveError = "archive refused by fake server"
	f.mu.Unlock()
	ownSock := filepath.Join(dir, "agent-net-herdr.sock")
	n.d.herdrOwnMu.Lock()
	n.d.herdrOwnSocket = ownSock
	n.d.herdrOwnMu.Unlock()
	n.d.recordHerdrPane(sid, herdrOpenedPane{bin: bin, socket: ownSock, pane: "w1:p9", tab: "w1:t9"})

	if _, err := n.d.sessionStopLocal(context.Background(), sid); err == nil {
		t.Fatal("want archive failure")
	}
	if _, ok := n.d.hostedPane(sid); !ok {
		t.Fatal("failed stop cleared the hosted herdr pane record")
	}
	if _, err := os.Stat(logFile); err == nil {
		raw, _ := os.ReadFile(logFile)
		t.Fatalf("failed stop closed the hosted herdr pane:\n%s", raw)
	}
}
