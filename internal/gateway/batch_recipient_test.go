package gateway

import (
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

func differentRecipientBatch(t *testing.T) (*Store, *clock, protocol.Message, []string) {
	t.Helper()
	s, c, outer, _, ids := nestedBatch(t)
	if _, err := s.db.Exec(`UPDATE messages SET recipient='different-recipient' WHERE id=?`, ids[0]); err != nil {
		t.Fatal(err)
	}
	return s, c, outer, ids
}

func addBatchRetries(t *testing.T, s *Store, ids []string) {
	t.Helper()
	for _, id := range ids {
		if _, err := s.db.Exec(`INSERT INTO delivery_retries(message_id,attempts,next_at) VALUES(?,1,1)`, id); err != nil {
			t.Fatal(err)
		}
	}
}

func requireNoBatchRetries(t *testing.T, s *Store, ids []string) {
	t.Helper()
	for _, id := range ids {
		var count int
		if err := s.db.QueryRow(`SELECT count(*) FROM delivery_retries WHERE message_id=?`, id).Scan(&count); err != nil || count != 0 {
			t.Errorf("retries for %s: %d, %v", id, count, err)
		}
	}
}

func TestBatchHoldDifferentRecipient(t *testing.T) {
	s, _, outer, ids := differentRecipientBatch(t)
	addBatchRetries(t, s, ids)
	if err := s.HoldDelivery(outer.ID, "held"); err != nil {
		t.Fatal(err)
	}
	requireStates(t, s, protocol.StateHeldBySession, ids)
	requireNoBatchRetries(t, s, ids)
}

func TestBatchReleaseDifferentRecipient(t *testing.T) {
	s, _, outer, ids := differentRecipientBatch(t)
	if _, err := s.db.Exec(`UPDATE messages SET state='held_by_session' WHERE id=? OR batch_id<>''`, outer.ID); err != nil {
		t.Fatal(err)
	}
	addBatchRetries(t, s, ids)
	if err := s.ReleaseDelivery(outer.ID, "released"); err != nil {
		t.Fatal(err)
	}
	requireStates(t, s, protocol.StateDelivered, ids)
	requireNoBatchRetries(t, s, ids)
}

func TestBatchReportDifferentRecipient(t *testing.T) {
	s, _, outer, ids := differentRecipientBatch(t)
	if _, _, err := s.ApplyDeliveryReport(outer.ID, protocol.StateFailed, "failed"); err != nil {
		t.Fatal(err)
	}
	requireStates(t, s, protocol.StateFailed, ids)
}

func TestBatchExpireDifferentRecipient(t *testing.T) {
	s, c, outer, _ := differentRecipientBatch(t)
	if _, err := s.db.Exec(`UPDATE messages SET state='held_by_session', expires_at=? WHERE id=? OR batch_id=?`, c.now().Add(time.Hour).UnixNano(), outer.ID, outer.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE messages SET recipient='different-recipient' WHERE id IN (SELECT id FROM messages WHERE batch_id=? LIMIT 1)`, outer.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE messages SET expires_at=? WHERE id=?`, c.now().Add(-time.Second).UnixNano(), outer.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := s.Expire(); err != nil || n != 1 {
		t.Fatalf("expired %d: %v", n, err)
	}
	var count int
	if err := s.db.QueryRow(`SELECT count(*) FROM messages WHERE batch_id=? AND state='expired'`, outer.ID).Scan(&count); err != nil || count != 2 {
		t.Fatalf("expired originals: %d, %v", count, err)
	}
	if err := s.db.QueryRow(`SELECT count(*) FROM deliveries WHERE message_id IN (SELECT id FROM messages WHERE batch_id=?) AND state='expired' AND detail=?`, outer.ID, heldExpiredDetail).Scan(&count); err != nil || count != 2 {
		t.Fatalf("expired notes: %d, %v", count, err)
	}
}

func TestBatchReplyDifferentRecipient(t *testing.T) {
	s, _, outer, _ := differentRecipientBatch(t)
	if _, err := s.db.Exec(`UPDATE messages SET recipient='different-recipient' WHERE id IN (SELECT id FROM messages WHERE batch_id=? LIMIT 1)`, outer.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.StoreMessage(protocol.MsgSend{Sender: outer.To, Recipient: outer.From, Type: protocol.TypeReply, Body: "ok", ParentID: outer.ID, IdempotencyKey: "reply-cross-recipient"}); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := s.db.QueryRow(`SELECT count(*) FROM messages WHERE batch_id=? AND state='replied'`, outer.ID).Scan(&count); err != nil || count != 2 {
		t.Fatalf("replied originals: %d, %v", count, err)
	}
}
