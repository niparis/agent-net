package workers

import (
	"database/sql"
	"strings"
	"testing"
)

// The notice is stored for a session and skipped for the owner and a bot. The
// moved store code runs with no event hook too.
func TestNotStartedNoticeSkipsOwnerAndBot(t *testing.T) {
	events := 0
	s := openTestStore(t, func(d *StoreDeps) {
		d.EventTx = func(*sql.Tx, string, string, string, string, string) { events++ }
	})
	db := s.db.(*sql.DB)
	for _, harness := range []string{"bot", "owner", "claude"} {
		if _, err := db.Exec(`INSERT INTO sessions(id,node_id,harness,native_id,last_seen) VALUES(?,?,?,?,?)`,
			harness, "n1", harness, harness, 1); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	w := WorkerStart{Owner: "claude", Project: "demo", Harness: "claude", Permissions: "sandboxed", Ref: "r1"}
	for _, owner := range []string{"bot", "owner"} {
		w.Owner = owner
		if _, ok, err := s.notStartedNotice(tx, w, "box", "no room"); err != nil || ok {
			t.Fatalf("%s got a notice: %v", owner, err)
		}
	}
	w.Owner = "claude"
	n, ok, err := s.notStartedNotice(tx, w, "box", "no room")
	if err != nil || !ok || n.To != "claude" || !strings.Contains(n.Body, "no room") || events != 1 {
		t.Fatalf("session notice: %+v %v %v events=%d", n, ok, err, events)
	}
}
