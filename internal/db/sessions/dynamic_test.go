package sessions

import (
	"database/sql"
	"path/filepath"
	"slices"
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
