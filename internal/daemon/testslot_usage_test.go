package daemon

import (
	"testing"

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
