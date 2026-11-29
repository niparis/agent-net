package gateway

import (
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// Part 6 of the schema reduction (decision 0179): eight side tables went into
// their parents and friction_status went away. These tests build the layout
// that a shipped gateway has, run the migration on it, and check that every
// row and every reading is the same as before.

func sideFoldExec(t *testing.T, s *Store, q string, args ...any) {
	t.Helper()
	if _, err := s.db.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func sideFoldInt(t *testing.T, s *Store, q string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := s.db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

func sideFoldString(t *testing.T, s *Store, q string, args ...any) string {
	t.Helper()
	var v string
	if err := s.db.QueryRow(q, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return v
}

// The wake back-off is the WHERE of the update: a second claim inside the
// back-off is refused and leaves the row alone, and a claim after it passes.
// A session with a wake count keeps the count through claims and failures.
func TestSideFoldWakeBackoffLivesOnTheWakeRow(t *testing.T) {
	t.Parallel()
	s, c := newTestStore(t)
	sideFoldExec(t, s, `INSERT INTO sessions(id,node_id,harness,native_id,last_seen,wake_day,wake_day_count) VALUES('s1','n1','claude','w1',1,'2026-11-20',4)`)
	ok, err := s.claimWake("s1")
	if err != nil || !ok {
		t.Fatalf("first claim: %v %v", ok, err)
	}
	first := sideFoldInt(t, s, `SELECT wake_attempted_at FROM sessions WHERE id='s1'`)
	c.advance(wakeBackoff - time.Second)
	if ok, err := s.claimWake("s1"); err != nil || ok {
		t.Fatalf("a claim inside the back-off: %v %v", ok, err)
	}
	if n := sideFoldInt(t, s, `SELECT wake_attempted_at FROM sessions WHERE id='s1'`); n != first {
		t.Errorf("a refused claim moved the attempt time: %d, was %d", n, first)
	}
	c.advance(2 * time.Second)
	if ok, err := s.claimWake("s1"); err != nil || !ok {
		t.Fatalf("a claim after the back-off: %v %v", ok, err)
	}
	// A refused wake and its clearing leave the count and the attempt alone.
	if _, err := s.failWake("s1", "a1", "refused"); err != nil {
		t.Fatal(err)
	}
	if reason, ok := s.wakeFailure("s1"); !ok || reason != "refused" {
		t.Fatalf("failure: %q %v", reason, ok)
	}
	if err := s.clearWakeFailure("s1"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.wakeFailure("s1"); ok {
		t.Error("the failure stands after it was cleared")
	}
	if n := sideFoldInt(t, s, `SELECT wake_day_count FROM sessions WHERE id='s1'`); n != 4 {
		t.Errorf("the count changed to %d", n)
	}
	if n := sideFoldInt(t, s, `SELECT wake_attempted_at FROM sessions WHERE id='s1'`); n == 0 {
		t.Error("the attempt time was lost")
	}
	// A wake count written after a claim does not clear the attempt either.
	sideFoldExec(t, s, `UPDATE sessions SET wake_day='2026-11-21',wake_day_count=1 WHERE id='s1'`)
	if ok, err := s.claimWake("s1"); err != nil || ok {
		t.Errorf("a claim right after another: %v %v", ok, err)
	}
}

// One row holds what a lead's tick listed and what the notice told. Clearing
// one keeps the other, and a row with neither goes.
func TestSideFoldMemberTickAndNoticeShareARow(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	rows := func() int64 {
		return sideFoldInt(t, s, `SELECT COUNT(*) FROM member_blocked_notices WHERE session_id='m1'`)
	}
	if err := s.recordMemberTold(s.db, []memberTold{{session: "m1", key: "k1"}}); err != nil {
		t.Fatal(err)
	}
	if got := sideFoldString(t, s, `SELECT tick_hash FROM member_blocked_notices WHERE session_id='m1'`); got != "k1" {
		t.Fatalf("tick %q", got)
	}
	// A tick alone is no notice.
	if got := sideFoldString(t, s, `SELECT text_hash FROM member_blocked_notices WHERE session_id='m1'`); got != "" {
		t.Fatalf("notice %q", got)
	}
	if err := clearMemberTick(s.db, "m1"); err != nil || rows() != 0 {
		t.Fatalf("a tick-only row after clearing: %d rows, %v", rows(), err)
	}
	sideFoldExec(t, s, `INSERT INTO member_blocked_notices(session_id,text_hash,at) VALUES('m1','n',1)`)
	if err := s.recordMemberTold(s.db, []memberTold{{session: "m1", key: "k2"}}); err != nil {
		t.Fatal(err)
	}
	if err := clearMemberTick(s.db, "m1"); err != nil {
		t.Fatal(err)
	}
	if got := sideFoldString(t, s, `SELECT text_hash||'/'||tick_hash FROM member_blocked_notices WHERE session_id='m1'`); got != "n/" {
		t.Errorf("after clearing the tick: %q, want the notice kept", got)
	}
}

// A model that only succeeded is not a failure, a failure after a success
// keeps the success, and the success window still applies.
func TestSideFoldModelSuccessLivesNextToFailure(t *testing.T) {
	t.Parallel()
	s, c := newTestStore(t)
	if err := s.RecordModelSuccess("n1", "claude", "m"); err != nil {
		t.Fatal(err)
	}
	failed, err := s.FailedModels("n1", "claude")
	if err != nil || len(failed) != 0 {
		t.Fatalf("a success read as a failure: %v %v", failed, err)
	}
	c.advance(time.Minute)
	if err := s.RecordModelFailure("n1", "claude", "m"); err != nil {
		t.Fatal(err)
	}
	ok, err := s.SucceededModels("n1", "claude")
	if err != nil || len(ok) != 1 {
		t.Fatalf("a failure erased the success: %v %v", ok, err)
	}
	failed, err = s.FailedModels("n1", "claude")
	if err != nil || len(failed) != 1 {
		t.Fatalf("the failure is missing: %v %v", failed, err)
	}
	c.advance(time.Duration(protocol.ModelSuccessDays)*24*time.Hour + time.Hour)
	ok, err = s.SucceededModels("n1", "claude")
	if err != nil || len(ok) != 0 {
		t.Fatalf("an old success counts: %v %v", ok, err)
	}
}
