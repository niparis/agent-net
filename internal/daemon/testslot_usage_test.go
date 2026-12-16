package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// The test slot facts name the session that holds the slot and the sessions
// queued behind it, so a merger can see another session's suite.
func TestTestSlotUsageNamesHolderAndQueue(t *testing.T) {
	d := &Daemon{
		sessions: map[string]*localSession{
			"s_holder": {sessionID: "s_holder", info: protocol.SessionInfo{PID: 101, Name: "scout"}},
			"s_wait":   {sessionID: "s_wait", info: protocol.SessionInfo{PID: 202, Name: "relay"}},
		},
		workers: map[string]*worker{},
	}
	holder := &localConn{d: d, peerPID: 101}
	waiting := &localConn{d: d, peerPID: 202}
	d.testSlot = &testSlotState{conn: holder, parallel: 8}
	d.testWait = []*testSlotWaiter{{conn: waiting}}

	got := d.testSlotUsage()
	if got == nil || !got.Held || got.HeldBy != "s_holder" || got.HeldByName != "scout" || got.Parallel != 8 {
		t.Fatalf("holder: %+v", got)
	}
	if len(got.Queued) != 1 || got.Queued[0].SessionID != "s_wait" || got.Queued[0].Name != "relay" {
		t.Fatalf("queue: %+v", got.Queued)
	}
}

// A run named after its session registers shows the session's current
// agent-net name, not the harness title the daemon discovered.
func TestTestSlotUsageNamesLateRunsByTheirCurrentName(t *testing.T) {
	d := &Daemon{
		cfg: Config{testGatewayCall: func(_ context.Context, typ string, _ any) (json.RawMessage, bool, error) {
			if typ != "query.agent" {
				return nil, false, nil
			}
			out, err := json.Marshal(map[string]any{"agent": protocol.AgentView{SessionID: "s_holder", Harness: "claude",
				Profile: protocol.Profile{Name: "agent-net lead"}}})
			return out, true, err
		}},
		sessions: map[string]*localSession{
			"s_holder": {sessionID: "s_holder", info: protocol.SessionInfo{PID: 101, Name: "agent-net-v0.5.32-readiness"}},
		},
		workers: map[string]*worker{},
	}
	d.testSlot = &testSlotState{conn: &localConn{d: d, peerPID: 101}, parallel: 8}
	got := d.testSlotUsage()
	if got == nil || !got.Held || got.HeldByName != "agent-net lead" {
		t.Fatalf("holder: %+v", got)
	}
	t.Logf("test slot held by %q, the current agent-net name", got.HeldByName)
}

// The usage is part of a status read. A gateway that never answers the name
// lookup must not hold the read: it returns in time with the local title.
func TestTestSlotUsageBoundsTheGatewayNameRead(t *testing.T) {
	var deadlined bool
	d := &Daemon{
		cfg: Config{testGatewayCall: func(ctx context.Context, typ string, _ any) (json.RawMessage, bool, error) {
			if typ != "query.agent" {
				return nil, false, nil
			}
			_, deadlined = ctx.Deadline()
			select {
			case <-ctx.Done():
				return nil, true, ctx.Err()
			case <-time.After(10 * time.Second):
				return nil, true, errors.New("the gateway answered after the read gave up")
			}
		}},
		sessions: map[string]*localSession{
			"s_holder": {sessionID: "s_holder", info: protocol.SessionInfo{PID: 101, Name: "scout"}},
		},
		workers: map[string]*worker{},
	}
	d.testSlot = &testSlotState{conn: &localConn{d: d, peerPID: 101}, parallel: 8}

	start := time.Now()
	got := d.testSlotUsage()
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("usage read took %s, want it bounded by its gateway timeout", elapsed)
	}
	if !deadlined {
		t.Fatalf("the gateway name lookup had no deadline")
	}
	if got == nil || !got.Held || got.HeldByName != "scout" {
		t.Fatalf("holder: %+v, want the local title while the gateway is silent", got)
	}
}

// The holder is named by its current agent-net name when it asks for the slot.
func TestTestSlotNamesTheHolderByItsCurrentName(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, queueSet, withLoad(&fakeLoad{l: roomyLoad()}))
	_, id := helloPi(t, w.node, "holder", "/work/holder", true)
	if ls := w.d.sessionByID(id); ls != nil {
		w.d.mu.Lock()
		ls.info.Name = "agent-net-v0.5.32-readiness"
		w.d.mu.Unlock()
	}
	cliClient(t, w.node).mustCall(protocol.OpSessionRename, protocol.SessionRenameRequest{SessionID: id, Name: "agent-net lead"})
	eventually(t, "the current name", func() bool {
		v, err := w.d.agentView(context.Background(), id)
		return err == nil && v.Profile.Name == "agent-net lead"
	})
	if r := acquireTestSlot(t, cliClient(t, w.node), ""); !r.Admitted {
		t.Fatalf("acquire: %+v", r)
	}
	got := w.d.testSlotUsage()
	if got == nil || !got.Held || got.HeldBy != id || got.HeldByName != "agent-net lead" {
		t.Fatalf("holder: %+v", got)
	}
	t.Logf("test slot held by %q, the current agent-net name", got.HeldByName)
}

// A free slot reports the parallel count the next suite would get.
func TestTestSlotUsageGivesTheFreeParallel(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, queueSet, withLoad(&fakeLoad{l: roomyLoad()}))

	got := w.d.testSlotUsage()
	if got == nil || got.Held || got.Parallel != 5 {
		t.Fatalf("free slot: %+v, want not held with 5 parallel", got)
	}

	a := cliClient(t, w.node)
	if r := acquireTestSlot(t, a, ""); !r.Admitted {
		t.Fatalf("first suite: %+v", r)
	}
	b := cliClient(t, w.node)
	if r := acquireTestSlot(t, b, ""); r.Admitted {
		t.Fatalf("second suite was admitted: %+v", r)
	}
	got = w.d.testSlotUsage()
	if got == nil || !got.Held || got.Parallel != 5 || len(got.Queued) != 1 {
		t.Fatalf("held slot: %+v", got)
	}
}
