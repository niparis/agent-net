package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

func sharedCodexRestartFixture(t *testing.T) (*workerNode, *fakeShared, string) {
	t.Helper()
	isolateCodexTest(t)
	n, _, f := codexRoleFixture(t)
	f.set(fakeThread{ID: "restart-thread", Cwd: t.TempDir(), Source: "appServer", Status: "idle"})
	eventually(t, "thread registered", func() bool { return n.d.SessionID("codex", "restart-thread") != "" })
	sid := n.d.SessionID("codex", "restart-thread")
	eventually(t, "thread online", func() bool { a, err := n.d.agentView(context.Background(), sid); return err == nil && a.Online })
	return n, f, sid
}

func TestCodexSharedRestartKeepsThreadOnline(t *testing.T) {
	n, f, sid := sharedCodexRestartFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	r, err := n.d.restartSession(ctx, sid, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if r.NativeID != "restart-thread" || r.SessionID != sid {
		t.Fatalf("restart changed identity: %+v", r)
	}
	a, err := n.d.agentView(ctx, sid)
	if err != nil || !a.Online {
		t.Fatalf("session not online: %+v %v", a, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.threads["restart-thread"] == nil || f.threads["restart-thread"].DeveloperInstructions == "" {
		t.Fatal("restart did not send instructions")
	}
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
