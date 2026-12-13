package gateway

import (
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// scansOf returns the table scans in the query plan of a statement. Every
// placeholder gets a throwaway text value: the plan does not depend on it.
func scansOf(t testing.TB, s *Store, sql string, args ...any) []string {
	t.Helper()
	if n := strings.Count(sql, "?"); len(args) == 0 {
		for i := 0; i < n; i++ {
			args = append(args, "x")
		}
	}
	rows, err := s.db.Query("EXPLAIN QUERY PLAN "+sql, args...)
	if err != nil {
		t.Fatalf("explain: %v\n%s", err, sql)
	}
	defer rows.Close()
	var scans []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		// m and s are the aliases of messages and sessions in these statements.
		if regexp.MustCompile(`^SCAN (messages|m|sessions|s)( |$)`).MatchString(detail) {
			scans = append(scans, detail)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return scans
}

// The detector has to catch the scan these statements used to run, or the
// plan test below proves nothing.
func TestPlanCheckFlagsTheOldBatchScan(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	if got := scansOf(t, s, `SELECT id FROM messages WHERE batch_id=?`); len(got) == 0 {
		t.Fatal("a batch_id scan was not flagged")
	}
}

// Audit P6: these statements run under the single writer lock, so none of
// them may read the whole messages or sessions table.
func TestWriteStatementsDoNotScanMessages(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	stmts := map[string]string{
		"reply to a batch":       sqlReplyBatch,
		"hold batch":             sqlHoldCarried,
		"hold plain":             sqlHoldPlain,
		"hold retries":           sqlHoldRetries,
		"release batch":          sqlReleaseCarried,
		"release retries":        sqlReleaseRetries,
		"delivery report batch":  sqlReportCarried,
		"expire held note batch": sqlExpireHeldNoteCarried,
		"expire originals":       sqlExpireOriginals,
		"session stall reset":    sqlStalledReset,
		"expire due":             sqlExpireDue,
		"batch lookup":           `SELECT recipient, batch_json<>'' FROM messages WHERE id=?`,
	}
	for name, sql := range stmts {
		if got := scansOf(t, s, sql); len(got) > 0 {
			t.Errorf("%s scans: %v", name, got)
		}
	}
}

// A session that is not a foreground Pi one must not pay for the Pi clause,
// which no index can serve.
func TestSessionNameQueryScansOnlyForForegroundPi(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	plain, args := sessionNameQuery("n", "s", protocol.SessionInfo{Harness: "claude"})
	if got := scansOf(t, s, plain, args...); len(got) > 0 {
		t.Errorf("non-Pi name query scans: %v", got)
	}
	pi, args := sessionNameQuery("n", "s", protocol.SessionInfo{Harness: "pi", Mode: protocol.ModeForeground, PID: 7})
	if !strings.Contains(pi, "s.mode = 'background'") || len(args) != 3 {
		t.Errorf("a foreground Pi session lost its clause: %s %v", pi, args)
	}
}

// nestedBatch builds the case the batch statements exist for: an outer batch
// that carries an inner batch and one more message, all for one session.
func nestedBatch(t *testing.T) (s *Store, c *clock, outer, inner protocol.Message, ids []string) {
	t.Helper()
	s, c = newTestStore(t)
	a, b := twoSessions(t, s)
	busyStatus(t, s, b, "busy")
	hold := func(key string) {
		t.Helper()
		c.advance(time.Minute)
		m, _, err := s.StoreMessage(protocol.MsgSend{Sender: a, Recipient: b, Type: protocol.TypeRequest, Body: key, IdempotencyKey: key})
		if err != nil || !s.HoldForBusy(m) {
			t.Fatalf("hold %s: %v", key, err)
		}
		ids = append(ids, m.ID)
	}
	hold("one")
	hold("two")
	busyStatus(t, s, b, "idle")
	inner, _, err := releaseOne(t, s, b, false)
	if err != nil {
		t.Fatal(err)
	}
	busyStatus(t, s, b, "busy")
	if !s.HoldForBusy(inner) {
		t.Fatal("the inner batch was not held again")
	}
	hold("three")
	busyStatus(t, s, b, "idle")
	outer, _, err = releaseOne(t, s, b, false)
	if err != nil {
		t.Fatal(err)
	}
	return s, c, outer, inner, append(ids, inner.ID)
}

func requireStates(t *testing.T, s *Store, want string, ids []string) {
	t.Helper()
	for _, id := range ids {
		if m, _, _ := s.Message(id); m.State != want {
			t.Errorf("message %s is %q, want %q", id, m.State, want)
		}
	}
}

func TestNestedBatchHoldsAndReleasesAsOne(t *testing.T) {
	t.Parallel()
	s, _, outer, _, ids := nestedBatch(t)
	if err := s.HoldDelivery(outer.ID, "held"); err != nil {
		t.Fatal(err)
	}
	requireStates(t, s, protocol.StateHeldBySession, append(ids, outer.ID))
	if err := s.ReleaseDelivery(outer.ID, "released"); err != nil {
		t.Fatal(err)
	}
	requireStates(t, s, protocol.StateDelivered, append(ids, outer.ID))
}

func TestNestedBatchReportFailureReachesEveryOriginal(t *testing.T) {
	t.Parallel()
	s, _, outer, _, ids := nestedBatch(t)
	if _, _, err := s.ApplyDeliveryReport(outer.ID, protocol.StateFailed, "adapter gave up"); err != nil {
		t.Fatal(err)
	}
	requireStates(t, s, protocol.StateFailed, append(ids, outer.ID))
}

// The outer batch expires with the messages it carries directly. Expiry never
// went deeper than that, and this keeps it so.
func TestNestedBatchExpiresWithItsCarriedMessages(t *testing.T) {
	t.Parallel()
	s, c, outer, inner, ids := nestedBatch(t)
	if err := s.HoldDelivery(outer.ID, "held"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE messages SET expires_at=?`, c.now().Add(time.Hour).UnixNano()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE messages SET expires_at=? WHERE id=?`, c.now().Add(-time.Second).UnixNano(), outer.ID); err != nil {
		t.Fatal(err)
	}
	if n, err := s.Expire(); err != nil || n != 1 {
		t.Fatalf("expired %d, %v; want only the outer batch", n, err)
	}
	var direct []string
	for _, id := range ids {
		var batchID string
		if err := s.db.QueryRow(`SELECT batch_id FROM messages WHERE id=?`, id).Scan(&batchID); err != nil {
			t.Fatal(err)
		}
		if batchID == outer.ID {
			direct = append(direct, id)
		}
	}
	if len(direct) != 2 {
		t.Fatalf("the outer batch carries %d messages directly, want 2", len(direct))
	}
	requireStates(t, s, protocol.StateExpired, append(direct, outer.ID))
	var held int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM deliveries WHERE state='expired' AND detail=?`, heldExpiredDetail).Scan(&held); err != nil || held != 3 {
		t.Fatalf("expired notes = %d, %v; want one per held message", held, err)
	}
	_ = inner
}

// Audit P6 (B12): the cost of the two calls the owner saw slow, on a store
// with many messages. Run it before and after a change to compare:
//
//	go test ./internal/gateway -run '^$' -bench WritePathsManyMessages
func BenchmarkWritePathsManyMessages(b *testing.B) {
	s, _ := newTestStore(b)
	node, _, err := s.CreateNode("h1", "linux")
	if err != nil {
		b.Fatal(err)
	}
	info := protocol.SessionInfo{Harness: "claude", NativeID: "bench", Name: "bench", Status: "idle"}
	id, err := s.UpsertSession(node, info)
	if err != nil {
		b.Fatal(err)
	}
	// 100000 delivered messages over 200 recipients, plus one waiting for id.
	if _, err := s.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<100000)
		INSERT INTO messages (id, conversation_id, sender, recipient, type, body, hop, idem_key, created_at, expires_at, state)
		SELECT 'm'||i, 'c'||(i%500), 'sender', 'r'||(i%200), 'message', 'x', 0, 'k'||i, i, 9000000000000000000, 'delivered' FROM n`); err != nil {
		b.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO messages (id, conversation_id, sender, recipient, type, body, hop, idem_key, created_at, expires_at, state)
		VALUES ('target','c','sender','r1','message','x',0,'ktarget',1,9000000000000000000,'dispatched')`); err != nil {
		b.Fatal(err)
	}
	b.Run("session.upsert", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			if _, err := s.db.Exec(`UPDATE sessions SET stalled_since=1 WHERE id=?`, id); err != nil {
				b.Fatal(err)
			}
			b.StartTimer()
			if _, err := s.UpsertSession(node, info); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("ApplyDeliveryReport", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			b.StopTimer()
			if _, err := s.db.Exec(`UPDATE messages SET state='dispatched' WHERE id='target'`); err != nil {
				b.Fatal(err)
			}
			b.StartTimer()
			if _, _, err := s.ApplyDeliveryReport("target", protocol.StateDelivered, ""+strconv.Itoa(i)); err != nil {
				b.Fatal(err)
			}
		}
	})
}
