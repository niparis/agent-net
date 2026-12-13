package gateway

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/sqlitecache"
)

func explainPlanText(t *testing.T, s *Store, query string) string {
	t.Helper()
	rows, err := s.db.Query("EXPLAIN QUERY PLAN "+query, make([]any, strings.Count(query, "?"))...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(lines, "\n")
}

func observedQueryPlan(t *testing.T, s *Store, call func() error, match func(string) bool) string {
	t.Helper()
	var query string
	s.connector.SetObserver(func(stmt sqlitecache.Statement) {
		if query == "" && match(stmt.Query) {
			query = stmt.Query
		}
	})
	err := call()
	s.connector.SetObserver(nil)
	if err != nil {
		t.Fatal(err)
	}
	if query == "" {
		t.Fatal("did not observe target query")
	}
	return explainPlanText(t, s, query)
}

func TestStallAndCountQueriesUseSelectiveIndexes(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	stall := observedQueryPlan(t, s, func() error {
		_, err := stallCandidates(s.db)
		return err
	}, func(q string) bool { return strings.Contains(q, "s.harness_activity") })
	if !strings.Contains(stall, "messages_waiting") || !strings.Contains(stall, "delivery_retries") {
		t.Fatalf("stall candidates do not use the waiting and retry indexes:\n%s", stall)
	}

	reminders := observedQueryPlan(t, s, func() error {
		return s.reminderCounts(&protocol.SessionCounts{})
	}, func(q string) bool {
		return strings.Contains(q, "PendingAnsweredAfterReminder") || strings.Contains(q, "idem_key") && strings.Contains(q, "reminder:")
	})
	if !strings.Contains(reminders, "idem_key") || strings.Contains(reminders, "SCAN n") {
		t.Fatalf("reminder counts scan message history:\n%s", reminders)
	}

	checks := observedQueryPlan(t, s, func() error {
		return s.checkCounts(&protocol.SessionCounts{})
	}, func(q string) bool { return strings.Contains(q, "idem_key") && strings.Contains(q, "check:") })
	if !strings.Contains(checks, "idem_key") || strings.Contains(checks, "SCAN messages") {
		t.Fatalf("check counts scan message history:\n%s", checks)
	}

	nudgePlan := explainPlanText(t, s, "SELECT id FROM messages WHERE "+emptyNudgeWhere)
	if !strings.Contains(nudgePlan, "messages_agent_net_pending") || !strings.Contains(nudgePlan, "messages_waiting (recipient=?)") {
		t.Fatalf("empty nudge retirement does not use pending and recipient/state indexes:\n%s", nudgePlan)
	}
}

func TestStuckNoticeRetirementUsesPendingIndex(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	plan := observedQueryPlan(t, s, func() error { return s.retireObsoleteStepTasks() }, func(q string) bool {
		return strings.Contains(q, "delivery:stuck:") && strings.HasPrefix(q, "SELECT")
	})
	if !strings.Contains(plan, "messages_agent_net_pending") {
		t.Fatalf("stuck notice retirement does not use messages_agent_net_pending:\n%s", plan)
	}
}

func TestEmptyNudgeIgnoresAnotherRecipientsBatchItem(t *testing.T) {
	t.Parallel()
	s, c := newTestStore(t)
	if _, err := s.db.Exec(`INSERT INTO messages(id,conversation_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state)
 VALUES('nudge_parent','c','agent-net','recipient-a','notification','nudge',0,'nudge:recipient-a',?,?, 'stored')`, c.t.UnixNano(), c.t.Add(time.Hour).UnixNano()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO messages(id,conversation_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state,batch_id)
 VALUES('other_batch_item','c','agent-net','recipient-b','notification','item',0,'item:other',?,?, 'stored','nudge_parent')`, c.t.UnixNano(), c.t.Add(time.Hour).UnixNano()); err != nil {
		t.Fatal(err)
	}
	if _, err := retireEmptyNudgeBatches(s.db); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := s.db.QueryRow(`SELECT state FROM messages WHERE id='nudge_parent'`).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "expired" {
		t.Fatalf("empty nudge state=%q, want expired", state)
	}
}

func TestStallCandidateTimingAgainstGeneratedHistory(t *testing.T) {
	s, _ := newTestStore(t)
	sender, recipient := twoSessions(t, s)
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.Prepare(`INSERT INTO messages(id,conversation_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state)
 VALUES(?, 'generated-history', ?, ?, 'notification', '', 0, ?, 1, 2, 'delivered')`)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10000; i++ {
		id := fmt.Sprintf("history-%d", i)
		if _, err := stmt.Exec(id, sender, recipient, id); err != nil {
			t.Fatal(err)
		}
	}
	if err := stmt.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	oldQuery := `SELECT s.id,COALESCE((SELECT MIN(m.created_at) FROM messages m WHERE m.recipient=s.id AND
 (m.state IN ('stored','dispatched') OR (m.state='failed' AND EXISTS(SELECT 1 FROM delivery_retries r WHERE r.message_id=m.id)))),0)
 FROM sessions s WHERE s.harness IN ('claude','codex','opencode','pi') AND s.online=1 AND s.worker='' AND s.waiting=''`
	start := time.Now()
	rows, err := s.db.Query(oldQuery)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		var pending int64
		if err := rows.Scan(&id, &pending); err != nil {
			t.Fatal(err)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	before := time.Since(start)
	start = time.Now()
	if _, err := stallCandidates(s.db); err != nil {
		t.Fatal(err)
	}
	after := time.Since(start)
	t.Logf("generated history rows=10000: old recipient-scan=%s, indexed candidate query=%s", before, after)
}
