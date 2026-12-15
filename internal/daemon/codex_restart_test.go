package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

func requireCodexControlLog(t *testing.T, n *workerNode, action, sid string) {
	t.Helper()
	line := "codex." + action + " session=" + sid + " thread=restart-thread"
	if count := strings.Count(n.logs.String(), line); count != 1 {
		t.Fatalf("want one %s log, got %d", action, count)
	}
}

func sharedCodexRestartFixture(t *testing.T, configure ...func(*Config)) (*workerNode, *fakeShared, string) {
	t.Helper()
	isolateCodexTest(t)
	n, _, f := codexRoleFixture(t, configure...)
	f.set(fakeThread{ID: "restart-thread", Cwd: t.TempDir(), Source: "appServer", Status: "idle", DeveloperInstructions: "outdated marker"})
	eventually(t, "thread registered", func() bool { return n.d.SessionID("codex", "restart-thread") != "" })
	sid := n.d.SessionID("codex", "restart-thread")
	eventually(t, "thread online", func() bool { a, err := n.d.agentView(context.Background(), sid); return err == nil && a.Online })
	return n, f, sid
}

// restartWithRole restarts like restartSession, but the record carries a role
// prompt. A restart reads the role from nowhere else: developer instructions
// hold only the role block (the charter rides each turn), so a session with
// no role has nothing to refresh.
func restartWithRole(ctx context.Context, n *workerNode, sid string, online bool) (protocol.StartedSession, error) {
	a, err := n.d.agentView(ctx, sid)
	if err != nil {
		return protocol.StartedSession{}, err
	}
	r := n.d.resumeRecord(a)
	r.InitialPrompt = restartRoleMarker
	return n.d.resumeOwnerCodexWithRefresh(ctx, r, "", "", true)
}

const restartRoleMarker = "role marker for the restart"

func TestCodexSharedRestartKeepsThreadOnline(t *testing.T) {
	n, f, sid := sharedCodexRestartFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	r, err := n.d.restartSession(ctx, sid, true, false)
	if err != nil {
		t.Fatal(err)
	}
	requireCodexControlLog(t, n, "restart", sid)
	requireCodexControlLog(t, n, "resume", sid)
	if r.NativeID != "restart-thread" || r.SessionID != sid {
		t.Fatalf("restart changed identity: %+v", r)
	}
	a, err := n.d.agentView(ctx, sid)
	if err != nil || !a.Online {
		t.Fatalf("session not online: %+v %v", a, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.archived["restart-thread"] != nil {
		t.Fatal("restart archived the thread")
	}
}

func TestCodexSharedResumeOfflineLoadedThread(t *testing.T) {
	n, _, sid := sharedCodexRestartFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := n.d.call(ctx, "session.remove", protocol.SessionRemove{SessionID: sid}); err != nil {
		t.Fatal(err)
	}
	a, err := n.d.agentView(ctx, sid)
	if err != nil || a.Online {
		t.Fatalf("expected offline record: %+v %v", a, err)
	}
	r, err := n.d.sessionResume(ctx, protocol.SessionResumeRequest{SessionID: sid})
	if err != nil {
		t.Fatal(err)
	}
	if r.SessionID != sid || r.NativeID != "restart-thread" {
		t.Fatalf("resume changed identity: %+v", r)
	}
	a, err = n.d.agentView(ctx, sid)
	if err != nil || !a.Online {
		t.Fatalf("session not online: %+v %v", a, err)
	}
}

func TestCodexSharedRestartRelayed(t *testing.T) {
	isolateCodexTest(t)
	remote, g, f := codexRoleFixture(t)
	caller := startWorkerNode(t, g, shortSet, nil)
	f.set(fakeThread{ID: "remote-thread", Cwd: t.TempDir(), Source: "appServer", Status: "idle"})
	eventually(t, "remote thread registered", func() bool { return remote.d.SessionID("codex", "remote-thread") != "" })
	sid := remote.d.SessionID("codex", "remote-thread")
	eventually(t, "remote thread online", func() bool { a, err := caller.d.agentView(context.Background(), sid); return err == nil && a.Online })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r, err := caller.d.restartSession(ctx, sid, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if r.SessionID != sid || r.NativeID != "remote-thread" {
		t.Fatalf("identity changed: %+v", r)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.archived["remote-thread"] != nil || f.threads["remote-thread"] == nil {
		t.Fatal("restart archived the remote thread")
	}
}

func TestCodexSharedResumeAfterStop(t *testing.T) {
	n, f, sid := sharedCodexRestartFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := n.d.sessionStopLocal(ctx, sid); err != nil {
		t.Fatal(err)
	}
	requireCodexControlLog(t, n, "stop", sid)
	eventually(t, "stopped thread offline", func() bool {
		a, err := n.d.agentView(ctx, sid)
		return err == nil && !a.Online && n.d.SessionID("codex", "restart-thread") == ""
	})
	r, err := n.d.sessionResume(ctx, protocol.SessionResumeRequest{SessionID: sid})
	if err != nil {
		t.Fatal(err)
	}
	requireCodexControlLog(t, n, "resume", sid)
	if r.SessionID != sid || r.NativeID != "restart-thread" {
		t.Fatalf("resume changed identity: %+v", r)
	}
	eventually(t, "resumed thread online", func() bool { a, err := n.d.agentView(ctx, sid); return err == nil && a.Online })
	if !f.has("restart-thread") {
		t.Fatal("thread was not restored")
	}
}

func TestCodexSharedRelayedResumeAfterRecordComesOnline(t *testing.T) {
	n, _, sid := sharedCodexRestartFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r, err := n.d.sessionResumeLocal(ctx, sid, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if r.SessionID != sid || r.NativeID != "restart-thread" {
		t.Fatalf("identity changed: %+v", r)
	}
}

func TestCodexSharedRestartOfflineLoadedThread(t *testing.T) {
	n, f, sid := sharedCodexRestartFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := n.d.call(ctx, "session.remove", protocol.SessionRemove{SessionID: sid}); err != nil {
		t.Fatal(err)
	}
	a, err := n.d.agentView(ctx, sid)
	if err != nil || a.Online {
		t.Fatalf("expected offline record: %+v %v", a, err)
	}
	r, err := restartWithRole(ctx, n, sid, false)
	if err != nil {
		t.Fatal(err)
	}
	if r.SessionID != sid || r.NativeID != "restart-thread" {
		t.Fatalf("identity changed: %+v", r)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.injected) != 1 || f.injected[0] != "restart-thread" {
		t.Fatalf("fresh instructions not injected: %v", f.injected)
	}
}

func TestCodexSharedRestartEmptyInstructions(t *testing.T) {
	n, f, sid := sharedCodexRestartFixture(t, func(c *Config) {
		c.testGatewayCall = func(_ context.Context, method string, _ any) (json.RawMessage, bool, error) {
			if method == "context.get" || method == "charter.global" {
				return json.RawMessage(`{}`), true, nil
			}
			return nil, false, nil
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if got := n.d.codexStartBlock(ctx, sid, "", ""); got != "" {
		t.Fatalf("expected empty instructions, got %q", got)
	}
	if _, err := n.d.restartSession(ctx, sid, true, false); err != nil {
		t.Fatal(err)
	}
	a, err := n.d.agentView(ctx, sid)
	if err != nil || !a.Online {
		t.Fatalf("session not online: %+v %v", a, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.injected) != 0 {
		t.Fatalf("injected empty instructions: %v", f.injected)
	}
}

func TestCodexSharedRestartKeepsMergerRole(t *testing.T) {
	n, _, sid := sharedCodexRestartFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a, err := n.d.agentView(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	a.Type = "merger"
	r, err := n.d.restartSessionView(ctx, a, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if r.Type != "merger" {
		t.Fatalf("restart lost merger role: %+v", r)
	}
}

func TestCodexSharedRestartRefreshesRoleInstructions(t *testing.T) {
	n, f, sid := sharedCodexRestartFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := restartWithRole(ctx, n, sid, true); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if got := f.threads["restart-thread"].DeveloperInstructions; !strings.Contains(got, restartRoleMarker) {
		t.Fatalf("restart did not send the role block: %q", got)
	}
	if len(f.injected) != 1 || f.injected[0] != "restart-thread" {
		t.Fatalf("role block not injected: %v", f.injected)
	}
}
