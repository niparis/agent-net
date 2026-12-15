package gateway

import (
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// A daemon that reports no limit clears it.
func TestLimitClearsWhenDaemonReportsNone(t *testing.T) {
	t.Parallel()
	s, c := newTestStore(t)
	_, b := twoSessions(t, s)
	var node string
	if err := s.db.QueryRow(`SELECT node_id FROM sessions WHERE id=?`, b).Scan(&node); err != nil {
		t.Fatal(err)
	}
	info := protocol.SessionInfo{Harness: "pi", NativeID: "nb", Name: "bob", LimitedUntil: c.t.Add(time.Hour).Unix(), LimitedReason: "usage limit"}
	if _, err := s.UpsertSession(node, info); err != nil {
		t.Fatal(err)
	}
	info.LimitedUntil, info.LimitedReason = 0, ""
	if _, err := s.UpsertSession(node, info); err != nil {
		t.Fatal(err)
	}
	if v, _, _ := s.Agent(b); v.LimitedUntil != 0 || v.LimitedReason != "" {
		t.Fatalf("limit kept: %+v", v)
	}
}

func TestIdleCheckSkipsLimitedSession(t *testing.T) {
	t.Parallel()
	s, c := newTestStore(t)
	a, b := twoSessions(t, s)
	_ = a
	var node string
	if err := s.db.QueryRow(`SELECT node_id FROM sessions WHERE id=?`, b).Scan(&node); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE sessions SET status='idle', last_active=? WHERE id=?", c.t.UnixNano(), b); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE sessions SET name='bob',name_fixed=1,task='build the thing',announced_at=?,task_started=? WHERE id=?`, c.t.UnixNano(), c.t.UnixNano(), b); err != nil {
		t.Fatal(err)
	}
	c.advance(idleCheckAfter + time.Minute)
	until := c.t.Add(time.Hour)
	if _, err := s.db.Exec(`UPDATE sessions SET limited_until=?,limited_reason='usage limit' WHERE id=?`, until.Unix(), b); err != nil {
		t.Fatal(err)
	}
	out, err := s.checkIdle()
	if err != nil || len(out) != 0 {
		t.Fatalf("a limited session was checked: %+v %v", out, err)
	}
	c.set(until.Add(time.Minute))
	if _, err := s.db.Exec("UPDATE sessions SET last_seen=?, last_active=? WHERE id=?", c.t.UnixNano(), c.t.Add(-idleCheckAfter-time.Minute).UnixNano(), b); err != nil {
		t.Fatal(err)
	}
	out, err = s.checkIdle()
	if err != nil || len(out) != 1 {
		t.Fatalf("no check after the reset: %+v %v", out, err)
	}
}

func TestReceiptNamesLimitedRecipient(t *testing.T) {
	t.Parallel()
	s, c := newTestStore(t)
	a, b := twoSessions(t, s)
	until := c.t.Add(102 * time.Minute) // 13:42 UTC
	if _, err := s.db.Exec(`UPDATE sessions SET limited_until=?,limited_reason='ChatGPT usage limit' WHERE id=?`, until.Unix(), b); err != nil {
		t.Fatal(err)
	}
	m, _, route, err := s.StoreLeadMessage(protocol.MsgSend{Sender: a, Recipient: b, Body: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	if m.To != b || m.State != protocol.StateStored {
		t.Fatalf("message not delivered as addressed: %+v", m)
	}
	if want := "bob hit its usage limit; it can answer after 13:42 UTC"; route != want {
		t.Fatalf("route = %q, want %q", route, want)
	}
	c.set(until.Add(time.Minute))
	if _, _, route, err = s.StoreLeadMessage(protocol.MsgSend{Sender: a, Recipient: b, Body: "again"}); err != nil || route != "" {
		t.Fatalf("limit over: route=%q err=%v", route, err)
	}
}
