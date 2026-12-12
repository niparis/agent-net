package gateway

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// A removal the daemon did not cause carries a reason. The gateway keeps it as
// the session.lost event, so the owner and the CTO can read why a session went
// offline. An ordinary removal adds no such event.
func TestSessionRemoveWithReasonRecordsTheSessionEvent(t *testing.T) {
	s, _ := newTestStore(t)
	g := &Gateway{store: s, logger: log.New(io.Discard, "", 0), conns: map[string]*nodeConn{}}
	node, _, err := s.CreateNode("mac", "darwin")
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "aod", Cwd: "/w/aod",
		Name: "AOD Video", Mode: protocol.ModeBackground})
	if err != nil {
		t.Fatal(err)
	}

	raw, _ := json.Marshal(protocol.SessionRemove{SessionID: id, Reason: "process gone, session file present"})
	if _, err := g.handle(context.Background(), &nodeConn{id: node}, "session.remove", raw); err != nil {
		t.Fatal(err)
	}
	events, err := s.Events("session.lost")
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0] != `reason="process gone, session file present"` {
		t.Fatalf("session.lost events = %q, want one with the reason", events)
	}
	view, ok, err := s.Agent(id)
	if err != nil || !ok {
		t.Fatalf("session %s: ok=%t err=%v", id, ok, err)
	}
	if view.Online {
		t.Fatal("the session stayed online after the removal")
	}

	// A removal without a reason (an owner stop, or a session this daemon
	// never held) adds no loss event.
	raw, _ = json.Marshal(protocol.SessionRemove{SessionID: id})
	if _, err := g.handle(context.Background(), &nodeConn{id: node}, "session.remove", raw); err != nil {
		t.Fatal(err)
	}
	if again, _ := s.Events("session.lost"); len(again) != 1 {
		t.Fatalf("a removal without a reason added a loss event: %q", again)
	}
}
