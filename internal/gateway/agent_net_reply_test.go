package gateway

import (
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// agentNetNotice stores a gateway notice from agent-net to session, as a sign-in
// ask or a loop tick does. agent-net has no session row, so the notice is
// written directly.
func agentNetNotice(t *testing.T, s *Store, session string) protocol.Message {
	t.Helper()
	m, created, err := s.storeOwnerNotice(s.db, agentNetSender, session, protocol.TypeNotification, "test-notice", "Sign in to the provider?")
	if err != nil || !created {
		t.Fatalf("notice: created=%v err=%v", created, err)
	}
	return m
}

// A reply to a notice from agent-net closes the notice. The reply goes to no
// session, so nothing is queued for delivery.
func TestReplyToAgentNetNoticeClosesIt(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	a, _ := twoSessions(t, s)
	notice := agentNetNotice(t, s, a)

	reply, created, _, err := s.StoreLeadMessage(protocol.MsgSend{Sender: a, Recipient: agentNetSender, ParentID: notice.ID, Body: "Signed in."})
	if err != nil || !created {
		t.Fatalf("reply: created=%v err=%v", created, err)
	}
	if reply.To != agentNetSender || reply.ParentID != notice.ID || reply.Type != protocol.TypeReply || reply.Body != "Signed in." {
		t.Fatalf("reply message = %+v", reply)
	}
	got, _, err := s.Message(notice.ID)
	if err != nil || got.State != protocol.StateReplied {
		t.Fatalf("notice state = %q, %v; want %q", got.State, err, protocol.StateReplied)
	}
	assertNotQueued(t, s, a, reply.ID)
}

// An ack closes a notice from agent-net the same way it closes a request.
func TestAckClosesAgentNetNotice(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	a, _ := twoSessions(t, s)
	notice := agentNetNotice(t, s, a)

	ack, created, _, err := s.StoreLeadMessage(protocol.MsgSend{Sender: a, Recipient: agentNetSender, ParentID: notice.ID, Ack: true})
	if err != nil || !created {
		t.Fatalf("ack: created=%v err=%v", created, err)
	}
	if ack.Type != protocol.TypeAck || ack.State != protocol.StateAcknowledged || ack.To != agentNetSender {
		t.Fatalf("ack message = %+v", ack)
	}
	got, _, err := s.Message(notice.ID)
	if err != nil || got.State != protocol.StateAcknowledged {
		t.Fatalf("notice state = %q, %v; want %q", got.State, err, protocol.StateAcknowledged)
	}
	assertNotQueued(t, s, a, ack.ID)
}

// assertNotQueued fails when message id is still waiting for delivery on the
// node that hosts session.
func assertNotQueued(t *testing.T, s *Store, session, id string) {
	t.Helper()
	pending, err := s.Pending(mustNode(t, s, session), true)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range pending {
		if m.ID == id {
			t.Fatalf("message %s is queued for delivery", id)
		}
	}
}

// agent-net has no inbox and a notice is not a request. A message to it with
// no parent, or a reply with an outcome, is refused, and nothing is stored.
func TestAgentNetRefusesWhatItCannotRead(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	a, _ := twoSessions(t, s)
	notice := agentNetNotice(t, s, a)
	cases := []struct {
		name, want string
		p          protocol.MsgSend
	}{
		{"no parent", "agent-net takes only replies", protocol.MsgSend{Sender: a, Recipient: agentNetSender, Body: "hello"}},
		{"outcome", "is a notification, not a request", protocol.MsgSend{Sender: a, Recipient: agentNetSender, ParentID: notice.ID, Body: "no", ReplyOutcome: protocol.ReplyOutcome{Outcome: "reject", Reason: "not needed"}}},
	}
	for _, c := range cases {
		_, created, _, err := s.StoreLeadMessage(c.p)
		if created || err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: created=%v err=%v; want a refusal containing %q", c.name, created, err, c.want)
		}
	}
	got, _, err := s.Message(notice.ID)
	if err != nil || got.State != protocol.StateStored {
		t.Fatalf("notice state = %q, %v; want %q after refusals", got.State, err, protocol.StateStored)
	}
}
