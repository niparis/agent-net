package daemon

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// The CTO's session_change replace moves a restart's work to a session on
// another machine. Here the old session ran on another machine and is stopped,
// and the session that replaced it runs on the CTO's machine.
func TestCTOReplaceMovesTheWorkAcrossMachines(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{})
	ctx := context.Background()
	if err := n.d.registerCTOSession(ctx); err != nil {
		t.Fatal(err)
	}
	st := g.gw.Store()
	demo := protocol.RepoInfo{Root: "/code/demo", Project: "demo"}
	elsewhere, _, err := st.CreateNode("elsewhere", "linux")
	if err != nil {
		t.Fatal(err)
	}
	old, err := st.UpsertSession(elsewhere, protocol.SessionInfo{Harness: "claude", NativeID: "old", Repo: demo})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetSessionOffline(elsewhere, old); err != nil {
		t.Fatal(err)
	}
	fresh, err := st.UpsertSession(n.d.NodeID(), protocol.SessionInfo{Harness: "claude", NativeID: "fresh", Repo: demo})
	if err != nil {
		t.Fatal(err)
	}
	before, ok, err := st.Agent(old)
	if err != nil || !ok || before.Profile.Name == "" {
		t.Fatalf("the old session has no name to carry: %+v %v", before, err)
	}
	raw, _ := json.Marshal(map[string]any{"action": "replace", "old_session": old, "new_session": fresh})
	if _, err := n.d.runCTOTool(ctx, "session_change", raw); err != nil {
		t.Fatalf("the CTO could not replace a session on another machine: %v", err)
	}
	a, ok, err := st.Agent(old)
	if err != nil || !ok || a.ReplacedBy != fresh || a.Profile.Name != "" {
		t.Fatalf("the old session is not replaced and unnamed: %+v %v", a, err)
	}
	b, ok, err := st.Agent(fresh)
	if err != nil || !ok || b.Profile.Name != before.Profile.Name {
		t.Fatalf("the new session did not take the name %q: %+v %v", before.Profile.Name, b, err)
	}
}

// A worker's daemon holds the caller it started with. When a replace moved that
// caller to a session on another machine, the daemon takes the new caller from
// the gateway, and its stored worker records follow.
func TestWorkerLearnsItsMovedCallerFromTheGateway(t *testing.T) {
	const stranger = "s_stranger"
	g := startGateway(t, t.TempDir(), "")
	n := startWorkerNode(t, g, shortSet, nil)
	ctx := context.Background()
	st := g.gw.Store()
	demo := protocol.RepoInfo{Root: "/code/demo", Project: "demo"}
	old, err := st.UpsertSession(n.d.NodeID(), protocol.SessionInfo{Harness: "claude", NativeID: "caller-old", Repo: demo})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetSessionOffline(n.d.NodeID(), old); err != nil {
		t.Fatal(err)
	}
	elsewhere, _, err := st.CreateNode("elsewhere", "linux")
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := st.UpsertSession(elsewhere, protocol.SessionInfo{Harness: "claude", NativeID: "caller-new", Repo: demo})
	if err != nil {
		t.Fatal(err)
	}
	sid, err := st.UpsertSession(n.d.NodeID(), protocol.SessionInfo{Harness: "claude", NativeID: "w-moved", Repo: demo,
		Worker: &protocol.WorkerInfo{ID: "w_moved", Owner: old, Project: "demo"}})
	if err != nil {
		t.Fatal(err)
	}
	n.d.wmu.Lock()
	n.d.workers["w_moved"] = &worker{id: "w_moved", sessionID: sid, owner: old, harness: "claude", project: "demo"}
	n.d.wmu.Unlock()
	if err := n.d.st.saveWorker(workerRow{ID: "w_moved", Owner: old, Harness: "claude", Project: "demo", StartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	res, err := st.ReplaceSessionForOwner(old, fresh, "owner")
	if err != nil || !res.Moved {
		t.Fatalf("owner replace across machines: %+v %v", res, err)
	}

	n.d.adoptMovedOwner(ctx, sid, fresh)

	n.d.wmu.Lock()
	running := n.d.workers["w_moved"].owner
	n.d.wmu.Unlock()
	if running != fresh {
		t.Fatalf("the running worker still names the replaced caller: %q, want %q", running, fresh)
	}
	rows, err := n.d.st.workers()
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.ID == "w_moved" && row.Owner != fresh {
			t.Fatalf("the stored worker still names the replaced caller: %+v", row)
		}
	}
	// A caller that the gateway does not name for the worker changes nothing.
	n.d.adoptMovedOwner(ctx, sid, stranger)
	n.d.wmu.Lock()
	running = n.d.workers["w_moved"].owner
	n.d.wmu.Unlock()
	if running != fresh {
		t.Fatalf("a session the gateway does not name changed the caller: %q", running)
	}
}

// A message from the new caller of a worker on another machine is the moment the
// daemon learns the move. The worker then takes the message as its owner's.
func TestWorkerLearnsItsMovedCallerWhenAMessageComes(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	n := startWorkerNode(t, g, shortSet, nil)
	st := g.gw.Store()
	demo := protocol.RepoInfo{Root: "/code/demo", Project: "demo"}
	old, err := st.UpsertSession(n.d.NodeID(), protocol.SessionInfo{Harness: "claude", NativeID: "caller-old", Repo: demo})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetSessionOffline(n.d.NodeID(), old); err != nil {
		t.Fatal(err)
	}
	elsewhere, _, err := st.CreateNode("elsewhere", "linux")
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := st.UpsertSession(elsewhere, protocol.SessionInfo{Harness: "claude", NativeID: "caller-new", Repo: demo})
	if err != nil {
		t.Fatal(err)
	}
	sid, err := st.UpsertSession(n.d.NodeID(), protocol.SessionInfo{Harness: "claude", NativeID: "w-message", Repo: demo,
		Worker: &protocol.WorkerInfo{ID: "w_message", Owner: old, Project: "demo"}})
	if err != nil {
		t.Fatal(err)
	}
	n.d.wmu.Lock()
	n.d.workers["w_message"] = &worker{id: "w_message", sessionID: sid, owner: old, harness: "claude", project: "demo"}
	n.d.wmu.Unlock()
	if res, err := st.ReplaceSessionForOwner(old, fresh, "owner"); err != nil || !res.Moved {
		t.Fatalf("owner replace across machines: %+v %v", res, err)
	}

	n.d.onDeliver(context.Background(), protocol.Message{ID: protocol.NewID("m"), ConversationID: protocol.NewID("c"),
		From: fresh, FromHarness: "claude", To: sid, Type: protocol.TypeNotification, Body: "the caller checks in",
		CreatedAt: time.Now(), ExpiresAt: time.Now().Add(protocol.DefaultTTL), State: protocol.StateStored})

	n.d.wmu.Lock()
	running := n.d.workers["w_message"].owner
	n.d.wmu.Unlock()
	if running != fresh {
		t.Fatalf("a message from the new caller did not move the worker's caller: %q, want %q", running, fresh)
	}
}
