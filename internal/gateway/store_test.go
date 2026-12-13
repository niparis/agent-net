package gateway

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// clock is the test clock. The gateway reads it from its own goroutines (the
// link handler, the cutover check) while a test moves it, so both sides take
// the lock.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// advance moves the test clock forward, for a machine that stays connected
// while the gateway's silence windows pass.
func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// set moves the test clock to an exact time. Tests write the clock only
// through set and advance: a wake goroutine may still be reading it.
func (c *clock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

func newTestStore(t testing.TB) (*Store, *clock) {
	t.Helper()
	s, err := OpenStore(seededStorePath(t, "gw.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	c := &clock{t: time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)}
	s.now = c.now
	_, _ = s.db.Exec(`INSERT INTO gateway_state(key,value,updated_at) VALUES('owed_replies_live_since',?,?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`,
		strconv.FormatInt(c.t.UnixNano(), 10), c.t.UnixNano())
	// Test sessions live in the test's own temporary folders. A test that
	// wants the temp rule sets s.tempFolders itself.
	s.tempFolders = []string{}
	return s, c
}

// readInbox marks the messages waiting for a session as delivered, the way the
// session does when it reads its inbox. The inbox limit (DefaultInboxLimit)
// counts waiting messages, so a test that sends one session more than that
// reads between sends.
func readInbox(t *testing.T, s *Store, session string) {
	t.Helper()
	if _, err := s.db.Exec(`UPDATE messages SET state=? WHERE recipient=? AND state IN (?,?)`,
		protocol.StateDelivered, session, protocol.StateStored, protocol.StateDispatched); err != nil {
		t.Fatal(err)
	}
}

// twoSessions makes two online sessions on two nodes.
func twoSessions(t *testing.T, s *Store) (a, b string) {
	t.Helper()
	n1, _, err := s.CreateNode("h1", "linux")
	if err != nil {
		t.Fatal(err)
	}
	n2, _, _ := s.CreateNode("h2", "linux")
	a, err = s.UpsertSession(n1, protocol.SessionInfo{Harness: "claude", NativeID: "na", Name: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	b, err = s.UpsertSession(n2, protocol.SessionInfo{Harness: "pi", NativeID: "nb", Name: "bob"})
	if err != nil {
		t.Fatal(err)
	}
	return a, b
}

func send(s *Store, from, to, key, parent string) (protocol.Message, bool, error) {
	return s.StoreMessage(protocol.MsgSend{Sender: from, Recipient: to, Body: "hi", IdempotencyKey: key, ParentID: parent})
}

func TestIdempotency(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	a, b := twoSessions(t, s)
	m1, created, err := send(s, a, b, "k1", "")
	if err != nil || !created {
		t.Fatalf("first send: %v created=%v", err, created)
	}
	m2, created, err := send(s, a, b, "k1", "")
	if err != nil || created {
		t.Fatalf("repeat: %v created=%v", err, created)
	}
	if m1.ID != m2.ID {
		t.Fatalf("repeat returned a new message: %s vs %s", m1.ID, m2.ID)
	}
	all, _ := s.Messages(mustNode(t, s, a), protocol.QueryMessages{})
	if len(all) != 1 {
		t.Fatalf("stored %d messages, want 1", len(all))
	}
}

func TestWorkerIdleNoticeRejectsSupersededTask(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	owner, peer := twoSessions(t, s)
	node, err := s.SessionNode(peer)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := s.UpsertSession(node, protocol.SessionInfo{
		Harness: "opencode", NativeID: "worker", Name: "shop worker",
		Worker: &protocol.WorkerInfo{ID: "w_test", Owner: owner},
	})
	if err != nil {
		t.Fatal(err)
	}
	task, _, err := s.StoreMessage(protocol.MsgSend{Sender: owner, Recipient: worker, Body: "first task", IdempotencyKey: "task-1"})
	if err != nil {
		t.Fatal(err)
	}
	firstNotice, created, err := s.StoreMessage(protocol.MsgSend{
		Sender: worker, Recipient: owner, Type: protocol.TypeReply, Body: "idle notice",
		ParentID: task.ID, IdempotencyKey: "idle-1", WorkerIdleNotice: true,
	})
	if err != nil || !created {
		t.Fatalf("first idle notice: %v created=%v", err, created)
	}
	followup, _, err := s.StoreMessage(protocol.MsgSend{Sender: owner, Recipient: worker, Body: "continue", IdempotencyKey: "task-2"})
	if err != nil {
		t.Fatal(err)
	}
	if again, created, err := s.StoreMessage(protocol.MsgSend{
		Sender: worker, Recipient: owner, Type: protocol.TypeReply, Body: "idle notice",
		ParentID: task.ID, IdempotencyKey: "idle-1", WorkerIdleNotice: true,
	}); err != nil || created || again.ID != firstNotice.ID {
		t.Fatalf("same-key retry after follow-up: message=%+v created=%v err=%v", again, created, err)
	}
	if _, _, err := s.StoreMessage(protocol.MsgSend{
		Sender: worker, Recipient: owner, Type: protocol.TypeReply, Body: "stale idle notice",
		ParentID: task.ID, IdempotencyKey: "idle-2", WorkerIdleNotice: true,
	}); err == nil {
		t.Fatal("accepted an idle notice for a superseded task")
	}
	if _, created, err := s.StoreMessage(protocol.MsgSend{
		Sender: worker, Recipient: owner, Type: protocol.TypeReply, Body: "next idle notice",
		ParentID: followup.ID, IdempotencyKey: "idle-3", WorkerIdleNotice: true,
	}); err != nil || !created {
		t.Fatalf("idle notice for current task: created=%v err=%v", created, err)
	}
}

func TestWorkerIdleNoticeSurvivesOwnerReplyFollowup(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	owner, peer := twoSessions(t, s)
	node, err := s.SessionNode(peer)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := s.UpsertSession(node, protocol.SessionInfo{
		Harness: "opencode", NativeID: "worker", Name: "shop worker",
		Worker: &protocol.WorkerInfo{ID: "w_test", Owner: owner},
	})
	if err != nil {
		t.Fatal(err)
	}
	task, _, err := s.StoreMessage(protocol.MsgSend{Sender: owner, Recipient: worker, Body: "first task", IdempotencyKey: "task-1"})
	if err != nil {
		t.Fatal(err)
	}
	handback, _, err := s.StoreMessage(protocol.MsgSend{
		Sender: worker, Recipient: owner, Type: protocol.TypeReply, Body: "finished the task",
		ParentID: task.ID, IdempotencyKey: "handback-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.StoreMessage(protocol.MsgSend{
		Sender: owner, Recipient: worker, Type: protocol.TypeReply, Body: "please continue",
		ParentID: handback.ID, IdempotencyKey: "owner-reply-1",
	}); err != nil {
		t.Fatal(err)
	}
	next, created, err := s.StoreMessage(protocol.MsgSend{
		Sender: worker, Recipient: owner, Type: protocol.TypeReply, Body: "idle notice after reply",
		ParentID: task.ID, IdempotencyKey: "idle-2", WorkerIdleNotice: true,
	})
	if err != nil || !created {
		t.Fatalf("idle notice after owner reply: message=%+v created=%v err=%v", next, created, err)
	}
	if again, created, err := s.StoreMessage(protocol.MsgSend{
		Sender: worker, Recipient: owner, Type: protocol.TypeReply, Body: "idle notice after reply",
		ParentID: task.ID, IdempotencyKey: "idle-2", WorkerIdleNotice: true,
	}); err != nil || created || again.ID != next.ID {
		t.Fatalf("idle notice retry after owner reply: message=%+v created=%v err=%v", again, created, err)
	}
}

func mustNode(t *testing.T, s *Store, session string) string {
	n, err := s.SessionNode(session)
	if err != nil || n == "" {
		t.Fatalf("session node: %q %v", n, err)
	}
	return n
}

func TestHopLimit(t *testing.T) {
	t.Parallel()
	s, c := newTestStore(t)
	a, b := twoSessions(t, s)
	m, _, err := send(s, a, b, "k0", "")
	if err != nil {
		t.Fatal(err)
	}
	from, to := b, a
	// Hops 1..8 are fine, hop 9 is refused. Keep under the rate limit.
	for i := 1; i <= protocol.MaxHop; i++ {
		c.advance(time.Minute)
		m, _, err = send(s, from, to, "k"+string(rune('a'+i)), m.ID)
		if err != nil {
			t.Fatalf("hop %d: %v", i, err)
		}
		if m.Hop != i {
			t.Fatalf("hop %d stored as %d", i, m.Hop)
		}
		from, to = to, from
	}
	c.advance(time.Minute)
	_, _, err = send(s, from, to, "kz", m.ID)
	var rj Rejection
	if !errors.As(err, &rj) || !strings.Contains(err.Error(), "hop") {
		t.Fatalf("hop 9: got %v, want hop rejection", err)
	}
}

func TestConversationBudget(t *testing.T) {
	t.Parallel()
	s, c := newTestStore(t)
	a, b := twoSessions(t, s)
	m, _, _ := send(s, a, b, "first", "")
	// Notifications chain on the first message's conversation without growing the hop:
	// reply to the root each time (b -> a), so hop stays 1.
	count := 1
	for ; count < protocol.MaxConvMessages; count++ {
		if count%15 == 0 {
			c.advance(time.Minute)
		}
		_, _, err := send(s, b, a, "r"+string(rune('A'+count/26))+string(rune('a'+count%26)), m.ID)
		if err != nil {
			t.Fatalf("message %d: %v", count+1, err)
		}
	}
	c.advance(time.Minute)
	_, _, err := send(s, b, a, "overflow", m.ID)
	if err == nil || !strings.Contains(err.Error(), "budget") {
		t.Fatalf("51st message: got %v, want budget rejection", err)
	}
}

func TestRateLimit(t *testing.T) {
	t.Parallel()
	s, c := newTestStore(t)
	a, b := twoSessions(t, s)
	for i := 0; i < protocol.RatePerMinute; i++ {
		if _, _, err := send(s, a, b, "k"+string(rune('a'+i)), ""); err != nil {
			t.Fatalf("message %d: %v", i+1, err)
		}
		readInbox(t, s, b)
	}
	if _, _, err := send(s, a, b, "extra", ""); err == nil || !strings.Contains(err.Error(), "rate") {
		t.Fatalf("21st message: got %v, want rate limit", err)
	}
	c.advance(10 * time.Second) // refills ~3 tokens
	if _, _, err := send(s, a, b, "later", ""); err != nil {
		t.Fatalf("after refill: %v", err)
	}
}

func TestBodyAndRecipientRules(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	a, b := twoSessions(t, s)
	big := protocol.MsgSend{Sender: a, Recipient: b, Body: strings.Repeat("x", protocol.MaxBodyBytes+1)}
	if _, _, err := s.StoreMessage(big); err == nil {
		t.Fatal("65 KiB body accepted")
	}
	big.Body = strings.Repeat("x", protocol.MaxBodyBytes)
	if _, _, err := s.StoreMessage(big); err != nil {
		t.Fatalf("64 KiB body refused: %v", err)
	}
	if _, _, err := send(s, a, "s_nope", "k", ""); err == nil {
		t.Fatal("unknown recipient accepted")
	}
	if _, _, err := send(s, a, a, "k2", ""); err == nil {
		t.Fatal("message to self accepted")
	}
}

func TestExpiry(t *testing.T) {
	t.Parallel()
	s, c := newTestStore(t)
	a, b := twoSessions(t, s)
	m, _, _ := send(s, a, b, "k", "")
	if n, _ := s.Expire(); n != 0 {
		t.Fatalf("expired %d messages too early", n)
	}
	nodeB := mustNode(t, s, b)
	if p, _ := s.Pending(nodeB, true); len(p) != 1 {
		t.Fatalf("pending = %d, want 1", len(p))
	}
	c.advance(protocol.DefaultTTL + time.Second)
	if n, _ := s.Expire(); n != 1 {
		t.Fatalf("expired %d, want 1", n)
	}
	got, _, _ := s.Message(m.ID)
	if got.State != protocol.StateExpired {
		t.Fatalf("state %s, want expired", got.State)
	}
	if p, _ := s.Pending(nodeB, true); len(p) != 0 {
		t.Fatal("expired message is still pending")
	}
}

func TestRepliedOnParent(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	a, b := twoSessions(t, s)
	m, _, _ := send(s, a, b, "k", "")
	if err := s.ApplyDelivery(m.ID, protocol.StateDelivered, ""); err != nil {
		t.Fatal(err)
	}
	r, _, err := send(s, b, a, "k2", m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if r.Type != protocol.TypeReply || r.ConversationID != m.ConversationID || r.Hop != 1 {
		t.Fatalf("reply not linked: %+v", r)
	}
	parent, _, _ := s.Message(m.ID)
	if parent.State != protocol.StateReplied {
		t.Fatalf("parent state %s, want replied", parent.State)
	}
	// A late delivery report must not undo replied.
	s.ApplyDelivery(m.ID, protocol.StateDelivered, "")
	parent, _, _ = s.Message(m.ID)
	if parent.State != protocol.StateReplied {
		t.Fatalf("state fell back to %s", parent.State)
	}
	// Only the parent's recipient may reply.
	if _, _, err := send(s, a, b, "k3", m.ID); err == nil {
		t.Fatal("the original sender replied to its own message")
	}
}

func TestEnrollCodeRules(t *testing.T) {
	t.Parallel()
	s, c := newTestStore(t)
	code, err := s.CreateEnrollCode(10 * time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(code) != 8 {
		t.Fatalf("code %q is not 8 characters", code)
	}
	if ok, _ := s.ConsumeEnrollCode(code); !ok {
		t.Fatal("fresh code refused")
	}
	if ok, _ := s.ConsumeEnrollCode(code); ok {
		t.Fatal("code worked twice")
	}
	code2, _ := s.CreateEnrollCode(10 * time.Minute)
	c.advance(10*time.Minute + time.Second)
	if ok, _ := s.ConsumeEnrollCode(code2); ok {
		t.Fatal("expired code accepted")
	}
	if ok, _ := s.ConsumeEnrollCode("WRONGONE"); ok {
		t.Fatal("unknown code accepted")
	}
}

func TestMessagesPageTotalAndOffset(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	a, b := twoSessions(t, s)
	for _, key := range []string{"page1", "page2", "page3"} {
		if _, _, err := send(s, a, b, key, ""); err != nil {
			t.Fatal(err)
		}
	}
	q := protocol.QueryMessages{SessionID: a, Limit: 2}
	first, total, err := s.MessagesPage(mustNode(t, s, a), q)
	if err != nil || total != 3 || len(first) != 2 {
		t.Fatalf("first: %v %d %v", first, total, err)
	}
	q.Offset = 2
	second, total, err := s.MessagesPage(mustNode(t, s, a), q)
	if err != nil || total != 3 || len(second) != 1 || second[0].ID == first[0].ID {
		t.Fatalf("second: %v %d %v", second, total, err)
	}
}

func TestMessagesPageSessionScope(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	a, b := twoSessions(t, s)
	otherNode, _, err := s.CreateNode("h3", "linux")
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.UpsertSession(otherNode, protocol.SessionInfo{Harness: "claude", NativeID: "nc", Name: "carol"})
	if err != nil {
		t.Fatal(err)
	}
	ownNode := mustNode(t, s, a)
	messages := []struct {
		id, conversation, sender, recipient string
		created                             int64
	}{
		{"sender-old", "conv-a", a, b, 1},
		{"recipient", "conv-a", b, a, 2},
		{"both", "conv-a", a, a, 3},
		{"sender-new", "conv-b", a, b, 4},
		{"other-session", "conv-a", c, b, 5},
		{"other-recipient", "conv-a", b, c, 6},
	}
	for i, m := range messages {
		_, err := s.db.Exec(`INSERT INTO messages
			(id,conversation_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state)
			VALUES(?,?,?,?,?,?,?,?,?,?,'stored')`, m.id, m.conversation, m.sender, m.recipient,
			"message", m.id, 0, "session-scope-"+strconv.Itoa(i), m.created, m.created+100)
		if err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		name, conversation string
		wantTotal          int
	}{
		{name: "all conversations", wantTotal: 4},
		{name: "one conversation", conversation: "conv-a", wantTotal: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := protocol.QueryMessages{SessionID: a, ConversationID: tc.conversation, Limit: 2}
			first, total, err := s.MessagesPage(ownNode, q)
			if err != nil || total != tc.wantTotal || len(first) != 2 {
				t.Fatalf("first page: ids=%v total=%d err=%v", messageIDs(first), total, err)
			}
			q.Offset = 1
			page, total, err := s.MessagesPage(ownNode, q)
			if err != nil || total != tc.wantTotal || len(page) != 2 {
				t.Fatalf("offset page: ids=%v total=%d err=%v", messageIDs(page), total, err)
			}
			want := []string{"both", "recipient"}
			if tc.conversation != "" {
				want = []string{"recipient", "sender-old"}
			}
			if got := messageIDs(page); strings.Join(got, ",") != strings.Join(want, ",") {
				t.Fatalf("offset ids=%v, want %v", got, want)
			}
		})
	}
	if _, _, err := s.MessagesPage(ownNode, protocol.QueryMessages{SessionID: c}); err == nil {
		t.Fatal("session owned by another node was accepted")
	}

	if _, err := s.db.Exec(`WITH RECURSIVE seq(x) AS (
		VALUES(1) UNION ALL SELECT x+1 FROM seq WHERE x<20000
	) INSERT INTO messages (id,conversation_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state)
	SELECT 'filler-'||x,'filler-conversation',?,?, 'message','filler',0,'filler-idem-'||x,x+100,x+200,'stored' FROM seq`, b, c); err != nil {
		t.Fatal(err)
	}

	cte, planArgs := sessionMessagesMatchedSQL(a, "")
	rows, err := s.db.Query(`EXPLAIN QUERY PLAN `+cte+msgSelect+` JOIN matched ON matched.rid=m.rowid
		WHERE 1 = 1 ORDER BY m.created_at DESC, m.rowid DESC LIMIT ? OFFSET ?`, append(planArgs, 2, 0)...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(detail)
		plan.WriteByte('\n')
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, index := range []string{"messages_author_time", "messages_recipient"} {
		if !strings.Contains(plan.String(), index) {
			t.Fatalf("session query plan does not use %s:\n%s", index, plan.String())
		}
	}
	if strings.Contains(plan.String(), "SCAN m ") || strings.Contains(plan.String(), "SCAN messages ") {
		t.Fatalf("session query scans all messages:\n%s", plan.String())
	}

	oldWhere := `(m.sender IN (SELECT id FROM sessions WHERE node_id = ?) OR m.recipient IN (SELECT id FROM sessions WHERE node_id = ?)) AND (m.sender = ? OR m.recipient = ?)`
	oldArgs := []any{ownNode, ownNode, a, a}
	started := time.Now()
	var oldTotal int
	if err := s.db.QueryRow(`SELECT count(*) FROM messages m WHERE `+oldWhere, oldArgs...).Scan(&oldTotal); err != nil {
		t.Fatal(err)
	}
	oldRows, err := s.db.Query(msgSelect+` WHERE `+oldWhere+` ORDER BY m.created_at DESC, m.rowid DESC LIMIT ? OFFSET ?`, append(oldArgs, 50, 0)...)
	if err != nil {
		t.Fatal(err)
	}
	for oldRows.Next() {
		if _, err := scanMessage(oldRows); err != nil {
			t.Fatal(err)
		}
	}
	if err := oldRows.Err(); err != nil {
		t.Fatal(err)
	}
	oldRows.Close()
	oldDuration := time.Since(started)

	started = time.Now()
	_, newTotal, err := s.MessagesPage(ownNode, protocol.QueryMessages{SessionID: a, Limit: 50})
	newDuration := time.Since(started)
	if err != nil || newTotal != oldTotal {
		t.Fatalf("new query total=%d old=%d err=%v", newTotal, oldTotal, err)
	}
	t.Logf("20006 messages: old count+page=%s, indexed count+page=%s", oldDuration, newDuration)
}

func messageIDs(messages []protocol.Message) []string {
	ids := make([]string, len(messages))
	for i, message := range messages {
		ids[i] = message.ID
	}
	return ids
}

func TestAgyWaitingDeliveryState(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	from, to := twoSessions(t, s)
	m, _, err := send(s, from, to, "wait-key", "")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.ApplyDelivery(m.ID, protocol.StateDispatched, "waiting for the session's next turn"); err != nil {
		t.Fatal(err)
	}
	got, _, err := s.Message(m.ID)
	if err != nil || got.State != protocol.StateDispatched || got.DeliveryDetail != "waiting for the session's next turn" {
		t.Fatalf("waiting: %+v %v", got, err)
	}
	if err = s.ApplyDelivery(m.ID, protocol.StateDelivered, "hook"); err != nil {
		t.Fatal(err)
	}
	if err = s.ApplyDelivery(m.ID, protocol.StateDispatched, "late waiting"); err != nil {
		t.Fatal(err)
	}
	got, _, _ = s.Message(m.ID)
	if got.State != protocol.StateDelivered || got.DeliveryDetail != "hook" {
		t.Fatalf("late update: %+v", got)
	}
}

func TestMessagesPagePeerFilter(t *testing.T) {
	s, _ := newTestStore(t)
	a, b := twoSessions(t, s)
	node, _, err := s.CreateNode("h3", "linux")
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "nc", Name: "carol"})
	if err != nil {
		t.Fatal(err)
	}
	for i, pair := range [][2]string{{a, b}, {b, a}, {a, c}} {
		if _, _, err := send(s, pair[0], pair[1], strconv.Itoa(i), ""); err != nil {
			t.Fatal(err)
		}
	}
	var q protocol.QueryMessages
	data, _ := json.Marshal(map[string]any{"session_id": a, "peer": b})
	if err := json.Unmarshal(data, &q); err != nil {
		t.Fatal(err)
	}
	got, total, err := s.MessagesPage(mustNode(t, s, a), q)
	if err != nil || total != 2 || len(got) != 2 {
		t.Fatalf("got %d messages, total %d, err %v", len(got), total, err)
	}
}

func TestMessagesPagePeerMatchesArchivedSenderName(t *testing.T) {
	s, _ := newTestStore(t)
	a, b := twoSessions(t, s)
	if _, _, err := send(s, b, a, "archived", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE sessions SET archived_at=1 WHERE id=?`, b); err != nil {
		t.Fatal(err)
	}
	got, total, err := s.MessagesPage(mustNode(t, s, a), protocol.QueryMessages{SessionID: a, Peer: "BOB"})
	if err != nil || total != 1 || len(got) != 1 {
		t.Fatalf("got %d messages, total %d, err %v", len(got), total, err)
	}
}
