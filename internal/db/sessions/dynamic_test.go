package sessions

import (
	"database/sql"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	storedb "github.com/niparis/agent-net/internal/db"
	_ "modernc.org/sqlite"
)

// newTestDB opens a temp store with the gateway's baseline schema, so the
// statements run against the real tables and never the real setup.
func newTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "sessions.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(storedb.Baseline()); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestResetStalledClearsOnlyTheNamedSessionsMark(t *testing.T) {
	db := newTestDB(t)
	if _, err := db.Exec(`INSERT INTO sessions(id,node_id,harness,native_id,last_seen,stalled_since,harness_activity) VALUES
		('a','n','claude','1',0,5,9),('b','n','claude','2',0,5,9)`); err != nil {
		t.Fatal(err)
	}
	if err := ResetStalled(db, "a"); err != nil {
		t.Fatal(err)
	}
	var a, b int
	if err := db.QueryRow(`SELECT (SELECT stalled_since FROM sessions WHERE id='a'),(SELECT stalled_since FROM sessions WHERE id='b')`).Scan(&a, &b); err != nil || a != 0 || b != 5 {
		t.Fatalf("marks = %d %d, %v; want 0 5", a, b, err)
	}
}

func TestNameRowsReadsTheSessionsThatHoldAName(t *testing.T) {
	db := newTestDB(t)
	if _, err := db.Exec(`INSERT INTO sessions(id,node_id,harness,native_id,last_seen,name,online,pid,mode) VALUES
		('me','n','claude','1',0,'proj',1,0,''),('other','n','claude','2',0,'proj 2',1,3,'foreground'),('off','n','claude','3',0,'proj 3',0,0,'')`); err != nil {
		t.Fatal(err)
	}
	query, args := NameQuery("n", "me", 0)
	got, err := NameRows(db, query, args...)
	want := []NameRow{{Name: "proj 2", Online: 1, NodeID: "n", Harness: "claude", Mode: "foreground", PID: 3}}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("rows = %+v, %v; want %+v", got, err, want)
	}
}

func TestWorkerByRefUsesIndexesAndMatchesSameRows(t *testing.T) {
	db := newTestDB(t)
	for _, m := range storedb.Migrations() {
		if _, err := db.Exec(m); err != nil {
			t.Fatalf("migration: %v", err)
		}
	}
	if _, err := db.Exec(`INSERT INTO nodes(id,hostname,os,token_hash,created_at) VALUES('n1','h1','linux','tok',1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO sessions(id,node_id,harness,native_id,last_seen,worker) VALUES
		('s_nonworker','n1','claude','1',1,''),
		('s_bad','n1','claude','2',1,'{not json'),
		('s_w1','n1','claude','3',1,'{"id":"w_shared","owner":"o1"}'),
		('s_w2','n1','claude','4',1,'{"id":"w_shared","owner":"o2"}'),
		('w_shared','n1','claude','5',1,'{"id":"w_other","owner":"o3"}')`); err != nil {
		t.Fatal(err)
	}
	one, _ := AgentSelects(GraphSQL{
		RegisteredMerger: "0",
		RepoTopAgent:     "''",
		MergerAgent:      "''",
	})
	// Direct session ID wins over worker ID match.
	a, err := WorkerByRef(db, one, "w_shared", "o1")
	if err != nil || a.SessionID != "w_shared" {
		t.Fatalf("session ID lookup = %+v, %v; want w_shared", a.SessionID, err)
	}
	// Non-worker session ID falls through to worker ID lookup.
	if _, err := db.Exec(`INSERT INTO sessions(id,node_id,harness,native_id,last_seen,worker) VALUES('w_solo','n1','claude','6',1,''),('s_solo','n1','claude','7',1,'{"id":"w_solo","owner":"o1"}')`); err != nil {
		t.Fatal(err)
	}
	a, err = WorkerByRef(db, one, "w_solo", "o1")
	if err != nil || a.SessionID != "s_solo" {
		t.Fatalf("non-worker fallback = %+v, %v; want s_solo", a.SessionID, err)
	}
	// Shared worker ID prefers matching owner and ignores malformed JSON.
	a, err = WorkerByRef(db, one, "s_w2", "o1")
	if err != nil || a.SessionID != "s_w2" {
		t.Fatalf("by session = %+v, %v; want s_w2", a.SessionID, err)
	}
	if _, err := db.Exec(`INSERT INTO sessions(id,node_id,harness,native_id,last_seen,worker) VALUES
		('s_dup1','n1','claude','8',1,'{"id":"w_dup","owner":"o1"}'),
		('s_dup2','n1','claude','9',1,'{"id":"w_dup","owner":"o2"}')`); err != nil {
		t.Fatal(err)
	}
	a, err = WorkerByRef(db, one, "w_dup", "o2")
	if err != nil || a.SessionID != "s_dup2" {
		t.Fatalf("owner tiebreak = %+v, %v; want s_dup2", a.SessionID, err)
	}
	planOf := func(q string, args ...any) string {
		rows, err := db.Query("EXPLAIN QUERY PLAN "+q, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatal(err)
			}
			lines = append(lines, detail)
		}
		return strings.Join(lines, " | ")
	}
	pkPlan := planOf(one+` WHERE s.worker<>'' AND s.id=? AND n.id IS NOT NULL LIMIT 1`, "s_w1")
	if !strings.Contains(pkPlan, "sqlite_autoindex_sessions_1") {
		t.Fatalf("session ID plan did not use primary key: %s", pkPlan)
	}
	workerPlan := planOf(one+` WHERE s.worker<>'' AND (CASE WHEN json_valid(s.worker) THEN json_extract(s.worker, '$.id') END)=? AND n.id IS NOT NULL ORDER BY (CASE WHEN json_valid(s.worker) THEN json_extract(s.worker, '$.owner') END=?) DESC LIMIT 1`, "w_dup", "o2")
	if !strings.Contains(workerPlan, "sessions_worker_id") {
		t.Fatalf("worker ID plan did not use sessions_worker_id: %s", workerPlan)
	}
	t.Logf("WorkerByRef PK plan: %s", pkPlan)
	t.Logf("WorkerByRef worker ID plan: %s", workerPlan)
}

type recordingSessionQuerier struct {
	db    *sql.DB
	query string
	args  []any
}

func (r *recordingSessionQuerier) Query(query string, args ...any) (*sql.Rows, error) {
	r.query, r.args = query, args
	return r.db.Query(query, args...)
}

func TestStallCandidatesStartsFromRetriesAndMatchesSameRows(t *testing.T) {
	db := newTestDB(t)
	if _, err := db.Exec(`INSERT INTO sessions(id,node_id,harness,native_id,last_seen,online,worker,waiting) VALUES
		('s1','n1','claude','1',1,1,'',''),
		('s2','n1','claude','2',1,1,'','');
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<=200)
		INSERT INTO messages(id,conversation_id,parent_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state)
		SELECT 'oldfail-'||i, 'cf-'||i, '', 's2', 's1', 'notification', 'b', 0, 'of-'||i, 5, 999, 'failed' FROM n;
		INSERT INTO messages(id,conversation_id,parent_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state) VALUES
		('m_retry','c1','','s2','s1','notification','b',0,'kr',100,999,'failed'),
		('m_open','c2','','s2','s1','notification','b',0,'ko',150,999,'stored'),
		('m_open2','c3','','s1','s2','notification','b',0,'ko2',200,999,'dispatched');
		INSERT INTO delivery_retries(message_id,attempts,next_at) VALUES('m_retry',1,1000);`); err != nil {
		t.Fatal(err)
	}
	rec := &recordingSessionQuerier{db: db}
	got, err := StallCandidates(rec)
	if err != nil {
		t.Fatal(err)
	}
	pending := map[string]int64{}
	for _, c := range got {
		pending[c.ID] = c.Pending
	}
	if pending["s1"] != 100 || pending["s2"] != 200 {
		t.Fatalf("pending = %+v; want s1=100 s2=200", pending)
	}
	rows, err := db.Query("EXPLAIN QUERY PLAN "+rec.query, rec.args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	joined := strings.Join(plan, " | ")
	if strings.Contains(joined, "messages_state") {
		t.Errorf("StallCandidates plan still scans messages_state: %s", joined)
	}
	if !strings.Contains(joined, "sqlite_autoindex_delivery_retries_1") || !strings.Contains(joined, "sqlite_autoindex_messages_1") {
		t.Errorf("StallCandidates retry_pending did not start from delivery_retries and seek message id: %s", joined)
	}
}
