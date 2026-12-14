package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/coder/websocket"
)

type retainedCodexFake struct{ closed bool }

func (f *retainedCodexFake) close() { f.closed = true }

func TestCodexRetentionShutdown(t *testing.T) {
	d := &Daemon{}
	f := &retainedCodexFake{}
	d.retainOwnerCodex("saved-thread", f)
	d.closeOwnerCodex()
	if !f.closed {
		t.Fatal("daemon shutdown leaked subscription")
	}
	next := &retainedCodexFake{}
	d.retainOwnerCodex("late-thread", next)
	if !next.closed {
		t.Fatal("shutdown accepted subscription")
	}
}

func TestCodexRetentionRestoredAfterRestart(t *testing.T) {
	isolateCodexTest(t)
	f := startFakeShared(t)
	f.set(fakeThread{ID: "live-thread", Cwd: t.TempDir(), Source: "cli", Status: "idle"})
	f.set(fakeThread{ID: "stopped-thread", Cwd: t.TempDir(), Source: "appServer", Status: "idle"})
	g := startGateway(t, t.TempDir(), "")
	n := codexNode(t, g, f)
	for _, id := range []string{"live-thread", "stopped-thread"} {
		rpc, err := n.d.dialOwnerCodex(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		n.d.retainOwnerCodex(id, rpc)
	}
	n.d.releaseOwnerCodex("stopped-thread")
	n.restart()
	eventually(t, "live Codex subscription restored by the adapter after restart", func() bool {
		n.d.ownerCodexMu.Lock()
		defer n.d.ownerCodexMu.Unlock()
		return n.d.ownerCodex["live-thread"] != nil
	})
	n.d.ownerCodexMu.Lock()
	defer n.d.ownerCodexMu.Unlock()
	params := sharedThreadParams(f, "live-thread")
	if params["sandbox"] != "danger-full-access" || params["approvalPolicy"] != "never" {
		t.Fatalf("retained policy = %v", params)
	}
	if n.d.ownerCodex["live-thread"] == nil {
		t.Fatal("live Codex thread lost its subscription after daemon restart")
	}
	if n.d.ownerCodex["stopped-thread"] != nil {
		t.Fatal("stopped Codex thread was retained after daemon restart")
	}
}

func TestCodexRetentionRestoredAfterReconnect(t *testing.T) {
	isolateCodexTest(t)
	f := startFakeShared(t)
	f.set(fakeThread{ID: "live-thread", Cwd: t.TempDir(), Source: "cli", Status: "idle"})
	g := startGateway(t, t.TempDir(), "")
	n := codexNode(t, g, f)
	old, err := n.d.dialOwnerCodex(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	n.d.retainOwnerCodex("live-thread", old)
	f.mu.Lock()
	conns := append([]*websocket.Conn(nil), f.conns...)
	f.mu.Unlock()
	for _, c := range conns {
		c.CloseNow()
	}
	eventually(t, "Codex subscription restored after shared-server reconnect", func() bool {
		n.d.ownerCodexMu.Lock()
		defer n.d.ownerCodexMu.Unlock()
		rpc, ok := n.d.ownerCodex["live-thread"].(*codexRPC)
		if !ok || rpc == old {
			return false
		}
		select {
		case <-rpc.dead:
			return false
		default:
			return true
		}
	})
}

// A shutdown runtime can remain in the loaded list while its listener drains.
type shutdownRetentionRPC struct {
	resumed bool
}

func (f *shutdownRetentionRPC) close() {}
func (f *shutdownRetentionRPC) call(_ context.Context, method string, _ any) (json.RawMessage, error) {
	switch method {
	case "thread/loaded/list":
		return json.RawMessage(`{"data":["interactive"]}`), nil
	case "thread/read":
		return json.RawMessage(`{"thread":{"id":"interactive","source":"appServer","status":{"type":"notLoaded"}}}`), nil
	case "thread/resume":
		f.resumed = true
		return json.RawMessage(`{}`), nil
	}
	return nil, fmt.Errorf("unexpected method %s", method)
}
func TestCodexDoesNotReviveShutdownThread(t *testing.T) {
	isolateCodexTest(t)
	d := &Daemon{}
	f := &shutdownRetentionRPC{}
	d.adoptOwnerCodexOn(context.Background(), f, func(context.Context) (ownerCodexRPC, error) { return f, nil })
	if f.resumed {
		t.Fatal("adoption resumed a shutdown thread still in the loaded list")
	}
}
