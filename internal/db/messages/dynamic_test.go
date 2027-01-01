package messages

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	storedb "github.com/niparis/agent-net/internal/db"
	_ "modernc.org/sqlite"
)

// newTestDB opens a temp store with the gateway's baseline schema and
// migrations, so the statements run against the real tables and indexes and
// never the real setup.
func newTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(storedb.Baseline()); err != nil {
		t.Fatal(err)
	}
	for _, m := range storedb.Migrations() {
		if _, err := db.Exec(m); err != nil {
			t.Fatalf("migration: %v", err)
		}
	}
	return db
}

func TestStoredByKeyPrefixLeavesOutARowThatDoesNotScan(t *testing.T) {
	db := newTestDB(t)
	if _, err := db.Exec(`INSERT INTO messages(id,conversation_id,parent_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state,files) VALUES
		('good','c','','s','r','request','',0,'item:1',1,2,'stored',''),
		('broken','c','','s','r','request','',0,'item:2',1,2,'stored','{'),
		('sent','c','','s','r','request','',0,'item:3',1,2,'delivered',''),
		('other','c','','s','r','request','',0,'else:1',1,2,'stored','')`); err != nil {
		t.Fatal(err)
	}
	got, err := StoredByKeyPrefix(db, "item:")
	if err != nil || len(got) != 1 || got[0].ID != "good" {
		t.Fatalf("messages = %+v, %v; want only the good one", got, err)
	}
}

func TestPendingRequestsSaysWhetherTheSenderStillWaits(t *testing.T) {
	db := newTestDB(t)
	if _, err := db.Exec(`INSERT INTO sessions(id,node_id,harness,native_id,last_seen,name,last_active) VALUES
		('a','n','claude','1',0,'Ann',0),('b','n','claude','2',0,'',0),('c','n','claude','3',0,'',20);
		INSERT INTO messages(id,conversation_id,parent_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state) VALUES
		('waits','c1','','a','b','request','',0,'k1',10,100,'stored'),
		('moved','c2','','c','b','request','',0,'k2',11,100,'stored')`); err != nil {
		t.Fatal(err)
	}
	got, err := PendingRequests(db, "", 0, 50)
	want := []PendingRequest{
		{ID: "waits", From: "a", To: "b", At: 10, FromName: "Ann", ToName: "b", Waiting: true},
		{ID: "moved", From: "c", To: "b", At: 11, FromName: "c", ToName: "b"},
	}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("pending = %+v, %v; want %+v", got, err, want)
	}
}

func explainPlan(t *testing.T, db *sql.DB, query string, args ...any) string {
	t.Helper()
	rows, err := db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("explain %q: %v", query, err)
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
	return strings.Join(lines, " | ")
}

type recordingRowsQuerier struct {
	db    *sql.DB
	query string
	args  []any
}

func (r *recordingRowsQuerier) Query(query string, args ...any) (*sql.Rows, error) {
	r.query, r.args = query, args
	return r.db.Query(query, args...)
}

func TestLoopStepIDsUsesRecipientIndexAndMatchesSameRows(t *testing.T) {
	db := newTestDB(t)
	if _, err := db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<=500)
		INSERT INTO messages(id,conversation_id,parent_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state)
		SELECT 'other-'||i, 'c-'||i, '', 'agent-net', 's_other_'||(i%20), 'notification', 'b', 0, 'step_'||i, 200+i, 999999, 'delivered' FROM n`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO messages(id,conversation_id,parent_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state) VALUES
		('s2','c','','agent-net','s_target','notification','b',0,'step_b',250,999999,'delivered'),
		('s1','c','','agent-net','s_target','notification','b',0,'step_a',200,999999,'delivered'),
		('old','c','','agent-net','s_target','notification','b',0,'step_old',199,999999,'delivered'),
		('human','c','','human','s_target','notification','b',0,'step_h',220,999999,'delivered'),
		('nonstep','c','','agent-net','s_target','notification','b',0,'other_1',220,999999,'delivered')`); err != nil {
		t.Fatal(err)
	}

	plan := explainPlan(t, db, loopStepIDs, "s_target", int64(200))
	if !strings.Contains(plan, "messages_recipient") {
		t.Errorf("LoopStepIDs plan did not use messages_recipient: %s", plan)
	}
	if strings.Contains(plan, "messages_author_time") || strings.Contains(plan, "messages_sender") {
		t.Errorf("LoopStepIDs plan still walks sender/created_at index: %s", plan)
	}

	got, err := New(db).LoopStepIDs(context.Background(), LoopStepIDsParams{Recipient: "s_target", CreatedAt: 200})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"s1", "s2"}
	if !slices.Equal(got, want) {
		t.Fatalf("LoopStepIDs = %v; want %v", got, want)
	}
}

func TestStoredByKeyPrefixUsesPartialIndexAndMatchesSameRows(t *testing.T) {
	db := newTestDB(t)
	if _, err := db.Exec(`INSERT INTO messages(id,conversation_id,parent_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state,files) VALUES
		('good','c','','s','r','request','',0,'owner_item:1',1,2,'stored',''),
		('sent','c','','s','r','request','',0,'owner_item:2',1,2,'delivered',''),
		('other','c','','s','r','request','',0,'else:1',1,2,'stored','')`); err != nil {
		t.Fatal(err)
	}
	rec := &recordingRowsQuerier{db: db}
	got, err := StoredByKeyPrefix(rec, "owner_item:")
	if err != nil || len(got) != 1 || got[0].ID != "good" {
		t.Fatalf("messages = %+v, %v; want only good", got, err)
	}
	plan := explainPlan(t, db, rec.query, rec.args...)
	if !strings.Contains(plan, "messages_stored_idem_key") {
		t.Errorf("StoredByKeyPrefix plan did not use messages_stored_idem_key: %s", plan)
	}
	if strings.Contains(plan, "messages_state") {
		t.Errorf("StoredByKeyPrefix plan still walks messages_state: %s", plan)
	}
}
