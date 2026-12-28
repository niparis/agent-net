package gateway

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// busyStatus reports a session's status the way a daemon does, keeping its
// harness and native ID so the upsert finds the same row.
func busyStatus(t *testing.T, s *Store, id, status string) {
	t.Helper()
	node := mustNode(t, s, id)
	var harness, native string
	if err := s.db.QueryRow(`SELECT harness, native_id FROM sessions WHERE id=?`, id).Scan(&harness, &native); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertSession(node, protocol.SessionInfo{Harness: harness, NativeID: native, Status: status}); err != nil {
		t.Fatal(err)
	}
}

// Part 2: a busy session holds its messages at the gateway, and the first
// ready report delivers them as one newest-first batch.
func TestBusySessionHoldsThenDeliversOneBatch(t *testing.T) {
	t.Parallel()
	s, c := newTestStore(t)
	a, b := twoSessions(t, s)
	busyStatus(t, s, b, "busy")
	var ids []string
	for i := 0; i < 3; i++ {
		c.advance(time.Minute)
		m, _, err := s.StoreMessage(protocol.MsgSend{Sender: a, Recipient: b, Type: protocol.TypeRequest,
			Body: "body-" + strconv.Itoa(i), IdempotencyKey: "k-" + strconv.Itoa(i)})
		if err != nil {
			t.Fatal(err)
		}
		if !s.HoldForBusy(m) {
			t.Fatalf("message %d was not held for a busy session", i)
		}
		ids = append(ids, m.ID)
	}
	if _, n, err := releaseOne(t, s, b, false); err != nil || n != 0 {
		t.Fatalf("released while still busy: n=%d err=%v", n, err)
	}
	busyStatus(t, s, b, "idle")
	carrier, n, err := releaseOne(t, s, b, false)
	if err != nil || n != 3 {
		t.Fatalf("release: n=%d err=%v", n, err)
	}
	if len(carrier.Batch) != 3 {
		t.Fatalf("batch carries %d original messages, want 3", len(carrier.Batch))
	}
	for i, want := range []string{ids[2], ids[1], ids[0]} {
		if carrier.Batch[i].ID != want {
			t.Fatalf("batch[%d] = %s, want newest first %s", i, carrier.Batch[i].ID, want)
		}
	}
	if !strings.Contains(carrier.Body, "3 messages arrived while you were busy. Act on the newest; read the older ones as context.") {
		t.Fatalf("batch header missing:\n%s", carrier.Body)
	}
	if strings.Index(carrier.Body, ids[2]) > strings.Index(carrier.Body, ids[0]) {
		t.Fatalf("the newest message is not first:\n%s", carrier.Body)
	}
	pending, err := s.Pending(mustNode(t, s, b), false)
	if err != nil || len(pending) != 1 || pending[0].ID != carrier.ID {
		t.Fatalf("pending = %+v, %v; want only the batch %s", pending, err, carrier.ID)
	}
	if err := s.ApplyDelivery(carrier.ID, protocol.StateDelivered, ""); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		m, ok, _ := s.Message(id)
		if !ok || m.State != protocol.StateDelivered {
			t.Fatalf("original %s is %q, want delivered", id, m.State)
		}
	}
	// A reply still names the original message it answers.
	if _, _, err := s.StoreMessage(protocol.MsgSend{Sender: b, Recipient: a, ParentID: ids[1],
		Type: protocol.TypeReply, Body: "answer", IdempotencyKey: "reply"}); err != nil {
		t.Fatal(err)
	}
	if m, _, _ := s.Message(ids[1]); m.State != protocol.StateReplied {
		t.Fatalf("the answered original is %q, want replied", m.State)
	}
}

// The batch carrier carries the newest sender's display name and harness, so
// an adapter's provenance line says who wrote it instead of falling back to
// the raw session ID with harness "unknown".
func TestBusyBatchCarrierKeepsSenderNameAndHarness(t *testing.T) {
	t.Parallel()
	s, c := newTestStore(t)
	a, b := twoSessions(t, s)
	busyStatus(t, s, b, "busy")
	for i := 0; i < 3; i++ {
		c.advance(time.Minute)
		m, _, err := s.StoreMessage(protocol.MsgSend{Sender: a, Recipient: b, Type: protocol.TypeRequest,
			Body: "body-" + strconv.Itoa(i), IdempotencyKey: "name-" + strconv.Itoa(i)})
		if err != nil {
			t.Fatal(err)
		}
		if !s.HoldForBusy(m) {
			t.Fatalf("message %d was not held", i)
		}
	}
	busyStatus(t, s, b, "idle")
	carrier, n, err := releaseOne(t, s, b, false)
	if err != nil || n != 3 {
		t.Fatalf("release: n=%d err=%v", n, err)
	}
	if carrier.FromName != "alice" || carrier.FromHarness != "claude" {
		t.Fatalf("carrier sender = %q (%q), want alice (claude)", carrier.FromName, carrier.FromHarness)
	}
	got, ok, err := s.Message(carrier.ID)
	if err != nil || !ok || got.FromName != "alice" || got.FromHarness != "claude" {
		t.Fatalf("stored carrier sender = %q (%q), %v", got.FromName, got.FromHarness, err)
	}
}

// A single held message goes as it is, with its own ID.
func TestBusySessionSingleMessageKeepsItsID(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	a, b := twoSessions(t, s)
	busyStatus(t, s, b, "busy")
	m, _, err := s.StoreMessage(protocol.MsgSend{Sender: a, Recipient: b, Type: protocol.TypeNotification,
		Body: "one", IdempotencyKey: "one"})
	if err != nil {
		t.Fatal(err)
	}
	if !s.HoldForBusy(m) {
		t.Fatal("not held")
	}
	busyStatus(t, s, b, "idle")
	carrier, n, err := releaseOne(t, s, b, false)
	if err != nil || n != 1 || carrier.ID != m.ID || len(carrier.Batch) != 0 {
		t.Fatalf("single release = %+v n=%d err=%v, want the original", carrier, n, err)
	}
}

// Part 2 and part c: a session that stays busy gets its held messages after
// BusyHoldLimit, and the release is logged.
func TestBusyHoldFallbackAfterLimit(t *testing.T) {
	t.Parallel()
	s, c := newTestStore(t)
	var logs []string
	s.logf = func(kind string, kv ...any) { logs = append(logs, kind) }
	a, b := twoSessions(t, s)
	busyStatus(t, s, b, "busy")
	m, _, err := s.StoreMessage(protocol.MsgSend{Sender: a, Recipient: b, Type: protocol.TypeNotification,
		Body: "late", IdempotencyKey: "late"})
	if err != nil {
		t.Fatal(err)
	}
	if !s.HoldForBusy(m) {
		t.Fatal("not held")
	}
	c.advance(BusyHoldLimit - time.Minute)
	if stuck, err := s.StuckBusySessions(); err != nil || len(stuck) != 0 {
		t.Fatalf("stuck before the limit = %v, %v", stuck, err)
	}
	c.advance(2 * time.Minute)
	stuck, err := s.StuckBusySessions()
	if err != nil || len(stuck) != 1 || stuck[0] != b {
		t.Fatalf("stuck after the limit = %v, %v", stuck, err)
	}
	carrier, n, err := releaseOne(t, s, b, true)
	if err != nil || n != 1 || carrier.ID != m.ID {
		t.Fatalf("fallback release = %+v n=%d err=%v", carrier, n, err)
	}
	if !containsLine(logs, "msg.held_busy") || !containsLine(logs, "msg.released_busy") {
		t.Fatalf("stage log lines = %v, want held and released", logs)
	}
}

func containsLine(lines []string, want string) bool {
	for _, line := range lines {
		if line == want {
			return true
		}
	}
	return false
}

// Part 3: urgent messages jump the batch order.
func TestUrgentJumpsTheBatch(t *testing.T) {
	t.Parallel()
	s, c := newTestStore(t)
	a, b := twoSessions(t, s)
	busyStatus(t, s, b, "busy")
	var ids []string
	for i := 0; i < 3; i++ {
		c.advance(time.Minute)
		m, _, err := s.StoreMessage(protocol.MsgSend{Sender: a, Recipient: b, Type: protocol.TypeRequest,
			Body: "m", IdempotencyKey: "u-" + strconv.Itoa(i), Urgent: i == 1})
		if err != nil {
			t.Fatal(err)
		}
		if !s.HoldForBusy(m) {
			t.Fatal("not held")
		}
		ids = append(ids, m.ID)
	}
	busyStatus(t, s, b, "idle")
	carrier, n, err := releaseOne(t, s, b, false)
	if err != nil || n != 3 {
		t.Fatalf("release: %d %v", n, err)
	}
	if carrier.Batch[0].ID != ids[1] {
		t.Fatalf("batch starts with %s, want the urgent %s", carrier.Batch[0].ID, ids[1])
	}
}

// Part 2 and part 5: msg.send holds for a busy session; the ready upsert
// releases the batch.
func TestSendToBusySessionIsHeld(t *testing.T) {
	s, c := newTestStore(t)
	a, b := twoSessions(t, s)
	busyStatus(t, s, b, "busy")
	c.advance(5 * time.Minute)
	g := &Gateway{store: s, conns: map[string]*nodeConn{}}
	nodeA := mustNode(t, s, a)
	sendOne := func(key string) map[string]any {
		t.Helper()
		raw, err := json.Marshal(protocol.MsgSend{Sender: a, Recipient: b, Type: protocol.TypeRequest,
			Body: key, IdempotencyKey: key})
		if err != nil {
			t.Fatal(err)
		}
		data, err := g.handle(context.Background(), &nodeConn{id: nodeA}, "msg.send", raw)
		if err != nil {
			t.Fatal(err)
		}
		return data.(map[string]any)
	}
	first := sendOne("first")["message"].(protocol.Message)
	if !first.HeldForBusy || first.State != protocol.StateStored {
		t.Fatalf("first send = %+v, want held at the gateway", first)
	}
	second := sendOne("second")
	if _, ok := second["queue"]; ok {
		t.Fatal("the send result still carries a queue receipt")
	}
	if a, _, _ := s.Agent(b); a.GatewayHeld != 2 || a.InSession != 0 {
		t.Fatalf("session counts = gw %d, in %d; want gw 2, in 0", a.GatewayHeld, a.InSession)
	}
	// The ready report sends the batch, and the originals stop waiting.
	nodeB := mustNode(t, s, b)
	upsert, _ := json.Marshal(protocol.SessionUpsert{Session: protocol.SessionInfo{Harness: "pi", NativeID: "nb", Status: "idle"}})
	if _, err := g.handle(context.Background(), &nodeConn{id: nodeB}, "session.upsert", upsert); err != nil {
		t.Fatal(err)
	}
	pending, err := s.Pending(nodeB, true)
	if err != nil || len(pending) != 1 || len(pending[0].Batch) != 2 {
		t.Fatalf("pending after ready = %+v, %v; want one batch of 2", pending, err)
	}
	if m, _, _ := s.Message(first.ID); m.HeldForBusy {
		t.Fatalf("the original %s is still marked held", first.ID)
	}
	// There is no node connection in this test, so the batch waits one more
	// step at the gateway; either way the originals no longer wait.
	if a, _, _ := s.Agent(b); a.GatewayHeld != 1 || a.InSession != 0 {
		t.Fatalf("session counts after ready = gw %d, in %d; want gw 1, in 0", a.GatewayHeld, a.InSession)
	}
}

// A file message that waits for a busy session is released on its own. The
// daemon collects files only from a message it is handed with its manifest,
// so a batch of messages with files would leave the files on the machine.
func TestBusyReleaseKeepsFilesOutOfTheBatch(t *testing.T) {
	t.Parallel()
	s, c := newTestStore(t)
	a, b := twoSessions(t, s)
	busyStatus(t, s, b, "busy")
	files := []protocol.FileEntry{{ID: "f1", Name: "verify-attach.txt", Size: 90, SHA256: filesTestSum}}
	var fileID string
	var plainIDs []string
	for i := 0; i < 3; i++ {
		c.advance(time.Minute)
		send := protocol.MsgSend{Sender: a, Recipient: b, Type: protocol.TypeRequest,
			Body: "body-" + strconv.Itoa(i), IdempotencyKey: "k-" + strconv.Itoa(i)}
		if i == 1 {
			send.Files = files
		}
		m, _, err := s.StoreMessage(send)
		if err != nil {
			t.Fatal(err)
		}
		if !s.HoldForBusy(m) {
			t.Fatalf("message %d was not held for a busy session", i)
		}
		if i == 1 {
			fileID = m.ID
		} else {
			plainIDs = append(plainIDs, m.ID)
		}
	}
	busyStatus(t, s, b, "idle")
	carriers, n, err := s.ReleaseBusyHold(b, false)
	if err != nil || n != 3 {
		t.Fatalf("release: n=%d err=%v", n, err)
	}
	if len(carriers) != 2 {
		t.Fatalf("released %d messages, want the file message alone and one batch of the rest", len(carriers))
	}
	var alone, batch protocol.Message
	for _, carrier := range carriers {
		if len(carrier.Batch) == 0 {
			alone = carrier
		} else {
			batch = carrier
		}
	}
	if alone.ID != fileID || len(alone.Files) != 1 {
		t.Fatalf("file message released as %q with %d files, want %q alone with its file", alone.ID, len(alone.Files), fileID)
	}
	if len(batch.Batch) != 2 || len(batch.Files) != 0 {
		t.Fatalf("batch carries %d messages and %d files, want 2 plain messages and no files", len(batch.Batch), len(batch.Files))
	}
	for _, m := range batch.Batch {
		if len(m.Files) != 0 {
			t.Fatalf("batch member %s has files, want none", m.ID)
		}
	}
	if batch.Batch[0].ID != plainIDs[1] || batch.Batch[1].ID != plainIDs[0] {
		t.Fatalf("batch order = %s, %s; want newest first", batch.Batch[0].ID, batch.Batch[1].ID)
	}
}

// A reply to a message held for a busy session must not close the held
// message's delivery state: when the turn ends, the message and its file still
// reach the recipient's inbox.
func TestReplyToBusyHeldMessageStillDeliversIt(t *testing.T) {
	t.Parallel()
	s, c := newTestStore(t)
	a, b := twoSessions(t, s)
	busyStatus(t, s, b, "busy")
	files := []protocol.FileEntry{{ID: "f1", Name: "recovery.bundle", Size: 90, SHA256: filesTestSum}}
	parent, _, err := s.StoreMessage(protocol.MsgSend{Sender: a, Recipient: b, Type: protocol.TypeRequest,
		Body: "the recovery bundle", IdempotencyKey: "held-file", Files: files})
	if err != nil {
		t.Fatal(err)
	}
	if !s.HoldForBusy(parent) {
		t.Fatal("the message was not held for the busy session")
	}
	c.advance(time.Minute)
	if _, _, err := s.StoreMessage(protocol.MsgSend{Sender: b, Recipient: a, ParentID: parent.ID,
		Type: protocol.TypeReply, Body: "thanks, I see it is held until turn end", IdempotencyKey: "reply-held"}); err != nil {
		t.Fatal(err)
	}
	got, _, err := s.Message(parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != protocol.StateStored || !got.HeldForBusy {
		t.Fatalf("held parent after reply = state %q held=%v, want stored and still held", got.State, got.HeldForBusy)
	}
	busyStatus(t, s, b, "idle")
	carrier, n, err := releaseOne(t, s, b, false)
	if err != nil || n != 1 || carrier.ID != parent.ID {
		t.Fatalf("release = %+v n=%d err=%v, want the held message %s", carrier, n, err, parent.ID)
	}
	if len(carrier.Files) != 1 || carrier.Files[0].Name != "recovery.bundle" {
		t.Fatalf("released files = %+v, want the recovery bundle", carrier.Files)
	}
	pending, err := s.Pending(mustNode(t, s, b), false)
	if err != nil || len(pending) != 1 || pending[0].ID != parent.ID || len(pending[0].Files) != 1 {
		t.Fatalf("pending after the turn = %+v, %v; want the held message with its file", pending, err)
	}
	if err := s.ApplyDelivery(parent.ID, protocol.StateDelivered, ""); err != nil {
		t.Fatal(err)
	}
	got, _, _ = s.Message(parent.ID)
	if got.State != protocol.StateDelivered {
		t.Fatalf("delivered parent state = %q, want delivered", got.State)
	}
}

// releaseOne releases a session's held messages for a test that expects them
// to go as one carrier, which holds when no held message has files.
func releaseOne(t *testing.T, s *Store, id string, force bool) (protocol.Message, int, error) {
	t.Helper()
	carriers, n, err := s.ReleaseBusyHold(id, force)
	if len(carriers) > 1 {
		t.Fatalf("released %d carriers, want one", len(carriers))
	}
	if len(carriers) == 0 {
		return protocol.Message{}, n, err
	}
	return carriers[0], n, err
}

// A held batch is batched again when the session turns busy just as it is
// released. Delivering the outer batch must close every original, at any
// depth, or the stall check counts them as pending forever.
func TestNestedBatchDeliveryClosesEveryOriginal(t *testing.T) {
	t.Parallel()
	s, c := newTestStore(t)
	a, b := twoSessions(t, s)
	busyStatus(t, s, b, "busy")
	var ids []string
	hold := func(key string) string {
		t.Helper()
		c.advance(time.Minute)
		m, _, err := s.StoreMessage(protocol.MsgSend{Sender: a, Recipient: b, Type: protocol.TypeRequest, Body: "body-" + key, IdempotencyKey: key})
		if err != nil || !s.HoldForBusy(m) {
			t.Fatalf("hold %s: %v", key, err)
		}
		ids = append(ids, m.ID)
		return m.ID
	}
	hold("one")
	hold("two")
	busyStatus(t, s, b, "idle")
	inner, n, err := releaseOne(t, s, b, false)
	if err != nil || n != 2 || len(inner.Batch) != 2 {
		t.Fatalf("first release: n=%d err=%v batch=%d", n, err, len(inner.Batch))
	}
	// The turn starts again before the batch is pushed: it is held again.
	busyStatus(t, s, b, "busy")
	if !s.HoldForBusy(inner) {
		t.Fatal("the dispatched batch was not held again")
	}
	hold("three")
	busyStatus(t, s, b, "idle")
	outer, n, err := releaseOne(t, s, b, false)
	if err != nil || n != 2 || len(outer.Batch) != 2 {
		t.Fatalf("second release: n=%d err=%v batch=%d", n, err, len(outer.Batch))
	}
	if err := s.ApplyDelivery(outer.ID, protocol.StateDelivered, ""); err != nil {
		t.Fatal(err)
	}
	for _, id := range append(ids, inner.ID) {
		if m, _, _ := s.Message(id); m.State != protocol.StateDelivered {
			t.Fatalf("message %s is %q, want delivered", id, m.State)
		}
	}
	// The recipient gets each body once: only the outer batch is pending work.
	pending, err := s.Pending(mustNode(t, s, b), false)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending after delivery = %+v, %v", pending, err)
	}
}

// pendingHas says whether a message waits for delivery to a session.
func pendingHas(t *testing.T, s *Store, session, id string) bool {
	t.Helper()
	ms, err := s.Pending(mustNode(t, s, session), true)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range ms {
		if m.ID == id {
			return true
		}
	}
	return false
}

// If the session goes ready between the busy check and the hold, the message
// must not stay held until the next status change or the 30 minute fallback.
func TestBusyHoldRaceReleasesWhenStatusFlipsBeforeHold(t *testing.T) {
	s, _ := newTestStore(t)
	a, b := twoSessions(t, s)
	busyStatus(t, s, b, "busy")
	flipped := false
	busyHoldRaceHook = func() {
		if flipped {
			return
		}
		flipped = true
		busyStatus(t, s, b, "idle")
	}
	defer func() { busyHoldRaceHook = func() {} }()
	g := &Gateway{store: s, conns: map[string]*nodeConn{}}
	raw, _ := json.Marshal(protocol.MsgSend{Sender: a, Recipient: b, Type: protocol.TypeNotification,
		Body: "race", IdempotencyKey: "race"})
	data, err := g.handle(context.Background(), &nodeConn{id: mustNode(t, s, a)}, "msg.send", raw)
	if err != nil {
		t.Fatal(err)
	}
	m := data.(map[string]any)["message"].(protocol.Message)
	if m.HeldForBusy {
		t.Fatalf("the message stayed held after the session went ready: %+v", m)
	}
	if stored, _, _ := s.Message(m.ID); stored.HeldForBusy {
		t.Fatal("the stored message is still marked held for busy")
	}
	if !pendingHas(t, s, b, m.ID) {
		t.Fatal("the released message is not queued for delivery")
	}
}
