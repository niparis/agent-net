package messages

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
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "messages.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(storedb.Baseline()); err != nil {
		t.Fatal(err)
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
