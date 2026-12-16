package workers

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	storedb "github.com/niparis/agent-net/internal/db"
	"github.com/niparis/agent-net/internal/db/dbtest"
	"github.com/niparis/agent-net/internal/protocol"
)

// The store hands its own connection to this package, so both the engine and a
// transaction must be a DBTX.
var (
	_ DBTX = (*storedb.DB)(nil)
	_ DBTX = (*sql.Tx)(nil)
)

// openTestDB opens a temp database with the real schema.
func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "workers.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(storedb.Baseline()); err != nil {
		t.Fatal(err)
	}
	return db
}

// The hand-written column list of the pick insert must match the table, in
// order: sqlc checks every static statement against the schema, and this is
// the one it cannot check.
func TestPickRowColumnsMatchTheTable(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	rows, err := db.Query(`SELECT name FROM pragma_table_info('pick_candidates') ORDER BY cid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var table []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		table = append(table, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(strings.Split(pickRowColumns, ","), "\n")
	want := strings.Join(table, "\n")
	if got != want {
		t.Fatalf("pick insert columns differ from the table: %s", dbtest.FirstDiff(got, want))
	}
}

// The pick insert writes what the store's own reader reads back: the position,
// the name, the pace figures and the two reasons.
func TestInsertPickRowsRoundTrip(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	room := 0.25
	rows := []protocol.PickCandidate{
		{Name: "pi m", Rule: protocol.PickRuleLevel},
		{Name: "claude n", Rule: protocol.PickRuleCell, PaceRoom: &room, PaceFactor: 1.5,
			SkippedReason: "quota", LeftOutReason: "paused"},
	}
	if err := InsertPickRows(db, "run_1", rows); err != nil {
		t.Fatal(err)
	}
	got, err := PickCandidateQuotaRows(db, "run_1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("rows = %+v, want 2", got)
	}
	if got[0].Name != "pi m" || got[0].PaceRoom.Valid {
		t.Fatalf("level row = %+v, want its name and no pace room", got[0])
	}
	if got[1].Pos != 1 || got[1].Name != "claude n" || !got[1].PaceRoom.Valid || got[1].PaceRoom.Float64 != room ||
		got[1].PaceFactor != 1.5 || got[1].SkippedReason != "quota" || got[1].LeftOutReason != "paused" {
		t.Fatalf("second row = %+v", got[1])
	}
}

// A session's usage is its largest running total per kind, and asking for one
// session leaves the others out.
func TestWorkerUsageKeepsTheLargestTotal(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	for _, r := range []struct {
		session string
		in, out int
	}{{"s_a", 100, 10}, {"s_a", 250, 40}, {"s_b", 7, 1}} {
		if _, err := db.Exec(`INSERT INTO worker_runs(node_id,session_id,harness,outcome,ended_at,usage_in,usage_out)
			VALUES('n',?,'pi','complete',1,?,?)`, r.session, r.in, r.out); err != nil {
			t.Fatal(err)
		}
	}
	all, err := WorkerUsage(db, nil)
	if err != nil || len(all) != 2 {
		t.Fatalf("WorkerUsage all = %+v, %v", all, err)
	}
	one, err := WorkerUsage(db, []string{"s_a"})
	if err != nil || len(one) != 1 {
		t.Fatalf("WorkerUsage(s_a) = %+v, %v", one, err)
	}
	if one[0].Session != "s_a" || one[0].Tokens.In != 250 || one[0].Tokens.Out != 40 {
		t.Fatalf("usage of s_a = %+v, want its largest total", one[0])
	}
}

// A session's usage object comes back as its JSON text, so the caller reads
// the token figures it stored.
func TestSessionUsageJSONReadsTheUsageObject(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	if _, err := db.Exec(`INSERT INTO sessions(id,node_id,harness,native_id,last_seen,worker)
		VALUES('s_a','n','pi','n_a',0,'{"usage":{"in":12,"out":3}}')`); err != nil {
		t.Fatal(err)
	}
	raw, err := SessionUsageJSON(db, "s_a")
	if err != nil {
		t.Fatal(err)
	}
	var usage protocol.RunTokens
	if err := json.Unmarshal([]byte(raw), &usage); err != nil {
		t.Fatalf("usage text %q: %v", raw, err)
	}
	if usage.In != 12 || usage.Out != 3 {
		t.Fatalf("usage = %+v, want 12 in and 3 out", usage)
	}
}

// A notice with the same sender and idempotency key is stored once, and only
// the first write says it stored the row.
func TestNoticeInsertIgnoreReportsTheFirstWriteOnly(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	m := protocol.Message{ID: "m_1", ConversationID: "c_1", From: "agent-net", To: "s_1",
		Type: protocol.TypeNotification, Body: "hello", IdempotencyKey: "notstarted:r_1",
		CreatedAt: now, ExpiresAt: now.Add(time.Hour), State: protocol.StateStored}
	stored, err := InsertNoticeIgnore(db, m)
	if err != nil || !stored {
		t.Fatalf("first insert = %v, %v, want stored", stored, err)
	}
	m.ID = "m_2"
	stored, err = InsertNoticeIgnore(db, m)
	if err != nil || stored {
		t.Fatalf("second insert = %v, %v, want a no-op", stored, err)
	}
}

// A known cause is never replaced by a later one.
func TestSetRunCauseKeepsTheFirstKnownCause(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	if _, err := db.Exec(`INSERT INTO worker_runs(node_id,session_id,harness,outcome,ended_at,cause)
		VALUES('n','s_a','pi','failed',1,'unknown')`); err != nil {
		t.Fatal(err)
	}
	if err := SetRunCause(db, "s_a", protocol.CauseTestFailure); err != nil {
		t.Fatal(err)
	}
	if err := SetRunCause(db, "s_a", protocol.CauseBriefDefect); err != nil {
		t.Fatal(err)
	}
	causes, err := LatestCauses(db, []string{"s_a"})
	if err != nil || len(causes) != 1 {
		t.Fatalf("LatestCauses = %+v, %v", causes, err)
	}
	if causes[0].Cause != protocol.CauseTestFailure {
		t.Fatalf("cause = %q, want the first known one", causes[0].Cause)
	}
}
