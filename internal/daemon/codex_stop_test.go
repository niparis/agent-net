package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func sharedCodexStopFixture(t *testing.T, status string) (*node, *fakeShared, string) {
	t.Helper()
	isolateCodexTest(t)
	f := startFakeShared(t)
	cwd := t.TempDir()
	f.set(fakeThread{ID: "stop-thread", Cwd: cwd, Name: "stop probe", Source: "appServer", Status: status})
	f.set(fakeThread{ID: "other-thread", Cwd: t.TempDir(), Source: "appServer", Status: "idle"})
	n := codexNode(t, startGateway(t, t.TempDir(), ""), f)
	cli := cliClient(t, n)
	eventually(t, "both shared threads online", func() bool {
		return len(codexAgents(t, cli)) == 2 && n.d.SessionID("codex", "stop-thread") != "" && n.d.SessionID("codex", "other-thread") != ""
	})
	return n, f, n.d.SessionID("codex", "stop-thread")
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
