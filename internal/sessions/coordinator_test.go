package sessions

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// testAgents is a lookup over views the test names, so a coordinator never
// needs the gateway's session SQL.
func testAgents(views ...protocol.AgentView) func(string) (protocol.AgentView, bool, error) {
	byID := make(map[string]protocol.AgentView, len(views))
	for _, v := range views {
		byID[v.SessionID] = v
	}
	return func(id string) (protocol.AgentView, bool, error) {
		v, ok := byID[id]
		return v, ok, nil
	}
}

// eventually polls cond until it holds, so no test waits a fixed time.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestWakeClaimBackoffAndRebind(t *testing.T) {
	s, clock := newTestStore(t)
	insertSession(t, s, "s1", "n1", "claude", "nat", "s1", "idle", false)
	if ok, err := s.ClaimWake("s1"); err != nil || !ok {
		t.Fatalf("first claim = %v,%v, want true", ok, err)
	}
	if ok, err := s.ClaimWake("s1"); err != nil || ok {
		t.Fatalf("claim during backoff = %v,%v, want false", ok, err)
	}
	clock.advance(WakeBackoff)
	if ok, err := s.ClaimWake("s1"); err != nil || !ok {
		t.Fatalf("claim after backoff = %v,%v, want true", ok, err)
	}

	c := NewCoordinator(s, CoordDeps{})
	c.SeedWakeClaims(map[string]WakeClaim{"s1": {Token: "tok", Node: "n1", Native: "nat"}})
	if err := c.RebindWake("n2", WakeRebind{SessionID: "s1", Token: "tok", NativeID: "nat2"}); err == nil {
		t.Fatal("another machine rebound the session")
	}
	if err := c.RebindWake("n1", WakeRebind{SessionID: "s1", Token: "wrong", NativeID: "nat2"}); err == nil {
		t.Fatal("a wrong token rebound the session")
	}
	if err := c.RebindWake("n1", WakeRebind{SessionID: "s1", Token: "tok", NativeID: "nat2"}); err != nil {
		t.Fatal(err)
	}
	var native string
	if err := s.db.QueryRow(`SELECT native_id FROM sessions WHERE id='s1'`).Scan(&native); err != nil || native != "nat2" {
		t.Fatalf("native id = %q,%v, want nat2", native, err)
	}
	if err := c.RebindWake("n1", WakeRebind{SessionID: "s1", Token: "tok", NativeID: "nat2"}); err == nil {
		t.Fatal("a replayed rebind was accepted")
	}
}

func TestWakeInFlightWhileTheMachineAnswers(t *testing.T) {
	s, _ := newTestStore(t)
	insertSession(t, s, "s1", "n1", "claude", "nat", "s1", "idle", false)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	c := NewCoordinator(s, CoordDeps{
		NodeOnline: func(string) (bool, bool) { return true, true },
		CallNode: func(ctx context.Context, nodeID, typ string, params any) (json.RawMessage, error) {
			entered <- struct{}{}
			<-release
			return json.RawMessage(`{"status":"started"}`), nil
		},
	})
	a := protocol.AgentView{SessionID: "s1", NodeID: "n1", Harness: "claude", NativeID: "nat"}
	if !c.WakeSessionAs(context.Background(), a, true, true) {
		t.Fatal("a loop wake of a wakeable session did not start")
	}
	<-entered
	if !c.WakeInFlight("s1") {
		t.Fatal("a wake the machine has not answered is not in flight")
	}
	close(release)
	eventually(t, "the wake to leave the flight set", func() bool { return !c.WakeInFlight("s1") })
	c.Close()
}

func TestStoodDownStopLiftAndRedirect(t *testing.T) {
	s, _ := newTestStore(t)
	insertSession(t, s, "lead", "n1", "claude", "l", "lead", "idle", false)
	insertSession(t, s, "old", "n1", "claude", "o", "old", "idle", false)
	insertSession(t, s, "new", "n1", "claude", "n", "new", "idle", true)

	if err := s.MarkSessionStopped("n2", "old"); err == nil {
		t.Fatal("another machine marked the session stopped")
	}
	if err := s.MarkSessionStopped("n1", "old"); err != nil {
		t.Fatal(err)
	}
	if !s.WakeBlocked("old") {
		t.Fatal("a stopped session is not blocked from waking")
	}

	// A request from the owner lifts the stop; anyone else's does not.
	fromPeer := protocol.Message{To: "old", Type: protocol.TypeRequest}
	if err := ClearStoppedTx(s.db, fromPeer, false); err != nil {
		t.Fatal(err)
	}
	if !s.WakeBlocked("old") {
		t.Fatal("a peer's request lifted the stop")
	}
	if err := ClearStoppedTx(s.db, fromPeer, true); err != nil {
		t.Fatal(err)
	}
	if s.WakeBlocked("old") {
		t.Fatal("the owner's request did not lift the stop")
	}

	// The successor chain sends a late message to the live session, and a
	// message from that session is never handed back to itself.
	must(t, exec(s, `UPDATE sessions SET stood_down='stopped', stood_down_for='new' WHERE id='old'`))
	insertMessage(t, s, "m1", "old", "stored")
	moved, ok, err := s.RedirectStoodDown(protocol.Message{ID: "m1", To: "old"})
	if err != nil || !ok || moved.To != "new" {
		t.Fatalf("redirect = %q,%v,%v, want new,true", moved.To, ok, err)
	}
	var note string
	must(t, s.db.QueryRow(`SELECT redirect_note FROM messages WHERE id='m1'`).Scan(&note))
	if !strings.Contains(note, "old") || !strings.Contains(note, "new") {
		t.Fatalf("redirect note = %q, want it to name both sessions", note)
	}
	insertSession(t, s, "self", "n1", "claude", "s", "self", "idle", false)
	must(t, exec(s, `UPDATE sessions SET stood_down='stopped', stood_down_for='new' WHERE id='self'`))
	insertMessage(t, s, "m2", "self", "stored")
	if _, ok, err := s.RedirectStoodDown(protocol.Message{ID: "m2", To: "self", From: "new"}); err != nil || ok {
		t.Fatalf("a message from the successor was handed to itself: %v,%v", ok, err)
	}
}

func TestWakeFailureNoticeAndClear(t *testing.T) {
	s, _ := newTestStore(t)
	s.deps.EventTx = func(q Execer, kind, nodeID, sessionID, messageID, detail string) {
		_, _ = q.Exec(`INSERT INTO wake_events(kind) VALUES(?)`, kind)
	}
	_, err := s.db.Exec(`CREATE TABLE wake_events(kind TEXT)`)
	must(t, err)
	insertSession(t, s, "target", "n1", "codex", "t", "target", "idle", false)
	insertSession(t, s, "sender", "n1", "claude", "s", "sender", "idle", true)
	insertMessage(t, s, "m1", "target", "stored")
	must(t, exec(s, `UPDATE messages SET expires_at=? WHERE id='m1'`, s.now().Add(time.Hour).UnixNano()))

	var dispatched []protocol.Message
	c := NewCoordinator(s, CoordDeps{Dispatch: func(ctx context.Context, m protocol.Message) bool {
		dispatched = append(dispatched, m)
		return true
	}})
	for _, transient := range []error{ErrNodeGone, ErrNodeOffline, context.Canceled, context.DeadlineExceeded} {
		c.WakeFailed(context.Background(), "target", "attempt", transient)
	}
	if _, ok := s.WakeFailure("target"); ok {
		t.Fatal("a transient error was recorded as a refusal")
	}
	c.WakeFailed(context.Background(), "target", "attempt", errors.New("the folder is not trusted"))
	reason, ok := s.WakeFailure("target")
	if !ok || !strings.Contains(reason, "not trusted") {
		t.Fatalf("wake failure = %q,%v", reason, ok)
	}
	if len(dispatched) != 1 || !strings.Contains(dispatched[0].Body, "could not be woken") {
		t.Fatalf("notices = %+v, want one wake failure notice", dispatched)
	}
	var events int
	must(t, s.db.QueryRow(`SELECT COUNT(*) FROM wake_events WHERE kind='msg.stored'`).Scan(&events))
	if events != 1 {
		t.Fatalf("events inside the transaction = %d, want 1", events)
	}
	must(t, s.ClearWakeFailure("target"))
	if _, ok := s.WakeFailure("target"); ok {
		t.Fatal("a worked wake did not clear the failure")
	}
}

func TestRelayTargetCapabilityAndErrors(t *testing.T) {
	s, _ := newTestStore(t)
	s.deps.Agent = testAgents(
		protocol.AgentView{SessionID: "own", NodeID: "n1", Harness: "owner", Online: true},
		protocol.AgentView{SessionID: "s2", NodeID: "n2", Harness: "claude", Online: false},
		protocol.AgentView{SessionID: "s3", NodeID: "n3", Harness: "claude", Online: false},
	)
	var asked []string
	var logged []string
	online := map[string]bool{"n1": true, "n2": true, "n3": false}
	calls := 0
	var answer json.RawMessage
	c := NewCoordinator(s, CoordDeps{
		LogLine:    func(event string, kv ...any) { logged = append(logged, event) },
		Hostname:   func(node string) string { return map[string]string{"n1": "h1", "n2": "h2", "n3": "h3"}[node] },
		NodeOnline: func(node string) (bool, bool) { return online[node], false },
		CallNode: func(ctx context.Context, nodeID, typ string, params any) (json.RawMessage, error) {
			calls++
			return answer, nil
		},
		RaiseTrustAsk: func(session, nodeID, hostname, path, project, requester string, servers []string) {
			asked = append(asked, session+"|"+path)
		},
	})
	resume := func(session string) []byte {
		raw, _ := json.Marshal(map[string]string{"owner_session": "own", "session_id": session})
		return raw
	}
	answer = json.RawMessage(`{"session_id":"s2","status":"started","harness":"claude","path":"/code/p"}`)
	data, err := c.HandleSessionRelay(context.Background(), "n1", protocol.FrameSessionResume, resume("s2"))
	if err != nil {
		t.Fatal(err)
	}
	if got := data.(protocol.StartedSession); got.NodeID != "n2" || got.Hostname != "h2" {
		t.Fatalf("relay result = %+v, want node n2", got)
	}
	if calls != 1 || len(logged) == 0 || logged[len(logged)-1] != "session.started" {
		t.Fatalf("calls = %d, log = %v, want one start", calls, logged)
	}

	answer = json.RawMessage(`{"session_id":"s2","status":"needs_trust","path":"/code/p","project":"p"}`)
	if _, err := c.HandleSessionRelay(context.Background(), "n1", protocol.FrameSessionResume, resume("s2")); err != nil {
		t.Fatal(err)
	}
	if len(asked) != 1 || asked[0] != "s2|/code/p" {
		t.Fatalf("trust asks = %v, want one for s2", asked)
	}

	// A machine that is offline is refused without a call.
	if _, err := c.HandleSessionRelay(context.Background(), "n1", protocol.FrameSessionResume, resume("s3")); err == nil || !strings.Contains(err.Error(), "h3 is offline") {
		t.Fatalf("offline refusal = %v", err)
	}

	// A dropped connection is "did not answer", not a refusal by the machine.
	online["n2"] = true
	c.deps.CallNode = func(ctx context.Context, nodeID, typ string, params any) (json.RawMessage, error) {
		return nil, ErrNodeGone
	}
	if _, err := c.HandleSessionRelay(context.Background(), "n1", protocol.FrameSessionResume, resume("s2")); err == nil || !strings.Contains(err.Error(), "did not answer") {
		t.Fatalf("dropped connection refusal = %v", err)
	}

	// Agent selection needs a target daemon that knows it.
	c.deps.CallNode = func(ctx context.Context, nodeID, typ string, params any) (json.RawMessage, error) {
		return answer, nil
	}
	raw, _ := json.Marshal(map[string]string{"owner_session": "own", "session_id": "s2", "agent_id": "a1"})
	if _, err := c.HandleSessionRelay(context.Background(), "n1", protocol.FrameSessionResume, raw); err == nil || !strings.Contains(err.Error(), "Agent selection") {
		t.Fatalf("capability refusal = %v", err)
	}
}

func TestFolderAndProcessRelays(t *testing.T) {
	s, _ := newTestStore(t)
	s.deps.Agent = testAgents(protocol.AgentView{SessionID: "own", NodeID: "n1", Harness: "owner", Online: true})
	online := map[string]bool{"n1": true, "n2": true, "n3": false}
	var logs []string
	var frames []string
	c := NewCoordinator(s, CoordDeps{
		LogLine:    func(event string, kv ...any) { logs = append(logs, event) },
		Hostname:   func(node string) string { return map[string]string{"n1": "h1", "n2": "h2", "n3": "h3"}[node] },
		NodeOnline: func(node string) (bool, bool) { return online[node], true },
		Nodes: func() ([]protocol.NodeView, error) {
			return []protocol.NodeView{{NodeID: "n1", Hostname: "h1"}, {NodeID: "n2", Hostname: "h2"}, {NodeID: "n3", Hostname: "h3"}}, nil
		},
		CallNode: func(ctx context.Context, nodeID, typ string, params any) (json.RawMessage, error) {
			frames = append(frames, typ)
			return json.RawMessage(`{"path":"/code/p","trusted":true,"choice":"mine","processes":[{"pid":7,"outcome":"stopped"}]}`), nil
		},
	})
	trust, _ := json.Marshal(protocol.SessionFolderTrustRelay{Owner: "own", NodeID: "n2", FolderTrustRequest: protocol.FolderTrustRequest{Path: "/code/p"}})
	data, err := c.HandleFolderTrustRelay(context.Background(), "n1", trust)
	if err != nil {
		t.Fatal(err)
	}
	if got := data.(protocol.FolderTrustResult); got.NodeID != "n2" || got.Hostname != "h2" {
		t.Fatalf("folder trust = %+v", got)
	}
	choice, _ := json.Marshal(protocol.SessionFolderMCPRelay{Owner: "own", NodeID: "n2"})
	if _, err := c.HandleFolderMCPRelay(context.Background(), "n1", choice); err != nil {
		t.Fatal(err)
	}
	stop, _ := json.Marshal(protocol.SessionProcessStopRelay{Owner: "own", ProcessStopRequest: protocol.ProcessStopRequest{NodeID: "n2", PIDs: []int{7}}})
	data, err = c.HandleProcessStopRelay(context.Background(), "n1", stop)
	if err != nil {
		t.Fatal(err)
	}
	if got := data.(protocol.ProcessStopResult); len(got.Processes) != 1 || got.Processes[0].Outcome != "stopped" {
		t.Fatalf("process stop = %+v", got)
	}
	if len(frames) != 3 || logs[len(logs)-1] != "session.process_stop" {
		t.Fatalf("frames = %v, logs = %v", frames, logs)
	}
	if _, err := c.HandleProcessStopRelay(context.Background(), "n1", stop); err != nil {
		t.Fatal(err)
	}

	// An empty pid list is refused before any call.
	empty, _ := json.Marshal(protocol.SessionProcessStopRelay{Owner: "own", ProcessStopRequest: protocol.ProcessStopRequest{NodeID: "n2"}})
	if _, err := c.HandleProcessStopRelay(context.Background(), "n1", empty); err == nil || !strings.Contains(err.Error(), "at least one pid") {
		t.Fatalf("empty pid refusal = %v", err)
	}
}

func TestDispatchRejectionsAndUnknownFrames(t *testing.T) {
	s, _ := newTestStore(t)
	insertSession(t, s, "s1", "n1", "claude", "s", "s1", "idle", true)
	c := NewCoordinator(s, CoordDeps{})

	if data, ok, err := c.Dispatch(context.Background(), "n1", "not.a.frame", nil); ok || err != nil || data != nil {
		t.Fatalf("unknown frame = %v,%v,%v, want not handled", data, ok, err)
	}
	raw, _ := json.Marshal(map[string]any{"id": "f1", "type": "session.rename", "session_id": "s1", "surprise": true})
	_, ok, err := c.Dispatch(context.Background(), "n1", "session.rename", raw)
	var rej Rejection
	if !ok || !errors.As(err, &rej) || !strings.Contains(err.Error(), "unknown argument") {
		t.Fatalf("operator decode = %v,%v, want a Rejection naming the argument", ok, err)
	}
	name, _ := json.Marshal(map[string]string{"session_id": "s1", "name": "CTO"})
	_, ok, err = c.Dispatch(context.Background(), "n1", "session.rename", name)
	if !ok || !errors.As(err, &rej) || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("reserved name = %v,%v, want a Rejection", ok, err)
	}
	archive, _ := json.Marshal(protocol.SessionRemove{SessionID: "s1"})
	if _, ok, err := c.Dispatch(context.Background(), "n1", "session.archive", archive); !ok || err != nil {
		t.Fatalf("session.archive = %v,%v, want handled", ok, err)
	}
	if _, ok, err := c.Dispatch(context.Background(), "n1", protocol.OpRoleNetwork, nil); !ok || err != nil {
		t.Fatalf("role network = %v,%v, want handled", ok, err)
	}
}

func TestLiveWakeOnlineWait(t *testing.T) {
	s, _ := newTestStore(t)
	s.deps.Agent = testAgents(protocol.AgentView{SessionID: "s1", NodeID: "n1", Online: false})
	wait := time.Minute
	c := NewCoordinator(s, CoordDeps{WakeOnlineWait: func() time.Duration { return wait }})
	wait = 40 * time.Millisecond
	err := c.AwaitOnline(context.Background(), "s1")
	if err == nil || !strings.Contains(err.Error(), "within 0s") || strings.Contains(err.Error(), "1m") {
		t.Fatalf("online wait error = %v, want the value set after NewCoordinator", err)
	}
}

func TestLiveSessionRelayWait(t *testing.T) {
	s, _ := newTestStore(t)
	s.deps.Agent = testAgents(
		protocol.AgentView{SessionID: "own", NodeID: "n1", Harness: "owner", Online: true},
		protocol.AgentView{SessionID: "s2", NodeID: "n2", Harness: "claude", Online: false},
	)
	wait := time.Minute
	seen := make(chan time.Duration, 1)
	c := NewCoordinator(s, CoordDeps{
		NodeOnline:       func(string) (bool, bool) { return true, true },
		Hostname:         func(string) string { return "h2" },
		SessionRelayWait: func() time.Duration { return wait },
		CallNode: func(ctx context.Context, nodeID, typ string, params any) (json.RawMessage, error) {
			deadline, ok := ctx.Deadline()
			if !ok {
				return nil, ErrNodeGone
			}
			seen <- time.Until(deadline)
			return nil, ErrNodeOffline
		},
	})
	wait = 40 * time.Millisecond
	raw, _ := json.Marshal(map[string]string{"owner_session": "own", "session_id": "s2"})
	if _, err := c.HandleSessionRelay(context.Background(), "n1", protocol.FrameSessionResume, raw); err == nil {
		t.Fatal("a dropped relay answered without an error")
	}
	left := <-seen
	if left <= 0 || left > time.Second {
		t.Fatalf("relay deadline left %s, want the 40ms set after NewCoordinator", left)
	}
}

func TestCloseIsIdempotentAndUnblocksAwaitOnline(t *testing.T) {
	s, _ := newTestStore(t)
	var mu sync.Mutex
	polls := 0
	s.deps.Agent = func(id string) (protocol.AgentView, bool, error) {
		mu.Lock()
		polls++
		mu.Unlock()
		return protocol.AgentView{SessionID: id, Online: false}, true, nil
	}
	c := NewCoordinator(s, CoordDeps{WakeOnlineWait: func() time.Duration { return time.Minute }})
	done := make(chan error, 1)
	go func() { done <- c.AwaitOnline(context.Background(), "s1") }()
	eventually(t, "the online wait to poll", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return polls > 0
	})
	c.Close()
	c.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("AwaitOnline after Close = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not unblock AwaitOnline")
	}
}
