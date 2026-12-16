package delivery

import (
	"context"
	"testing"

	storedb "github.com/niparis/agent-net/internal/db"
)

func insertOwnedChange(t *testing.T, d *storedb.DB, id, caller, state string) {
	t.Helper()
	if _, err := d.Exec(`INSERT INTO delivery_changes(id,project,branch,head_commit,revision,origin,caller,state,created_at,updated_at)
		VALUES(?,'p',?,'h',1,'{}',?,?,0,0)`, id, "b-"+id, caller, state); err != nil {
		t.Fatal(err)
	}
}

func insertStepTask(t *testing.T, d *storedb.DB, change, step, claimedBy, notices string) {
	t.Helper()
	if _, err := d.Exec(`INSERT INTO delivery_step_tasks(change_id,revision,step,for_step,after_merge,owner_node,claimed_by,created_at,notices)
		VALUES(?,1,?,'',0,'/caller',?,0,?)`, change, step, claimedBy, notices); err != nil {
		t.Fatal(err)
	}
}

func insertStoredMessage(t *testing.T, d *storedb.DB, id, recipient string) {
	t.Helper()
	if _, err := d.Exec(`INSERT INTO messages(id,conversation_id,parent_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state)
		VALUES(?,?,'','agent-net',?,'notification','body',0,?,0,0,'stored')`, id, "c-"+id, recipient, "k-"+id); err != nil {
		t.Fatal(err)
	}
}

// A caller hands on only the changes that still have work. Done and stopped
// changes keep their history under the old caller.
func TestMoveChangeCallerMovesOpenAndMergedChangesOnly(t *testing.T) {
	d := openDB(t)
	insertOwnedChange(t, d, "c1", "old", "open")
	insertOwnedChange(t, d, "c2", "old", "merged")
	insertOwnedChange(t, d, "c3", "old", "done")
	insertOwnedChange(t, d, "c4", "other", "open")

	n, err := New(d).MoveChangeCaller(context.Background(), MoveChangeCallerParams{NewCaller: "new", OldCaller: "old", Now: 7})
	if err != nil || n != 2 {
		t.Fatalf("MoveChangeCaller = %d, %v; want 2", n, err)
	}
	var got string
	if err := d.QueryRow(`SELECT group_concat(id||'='||caller||'@'||updated_at, ' ') FROM (SELECT * FROM delivery_changes ORDER BY id)`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if want := "c1=new@7 c2=new@7 c3=old@0 c4=other@0"; got != want {
		t.Fatalf("changes = %q; want %q", got, want)
	}
}

func TestMoveStepClaimsFollowOnlyChangesWithWork(t *testing.T) {
	d := openDB(t)
	insertOwnedChange(t, d, "c1", "old", "open")
	insertOwnedChange(t, d, "c3", "old", "done")
	insertStepTask(t, d, "c1", "review", "old", "{}")
	insertStepTask(t, d, "c3", "review", "old", "{}")

	n, err := New(d).MoveStepClaims(context.Background(), MoveStepClaimsParams{NewSession: "new", OldSession: "old"})
	if err != nil || n != 1 {
		t.Fatalf("MoveStepClaims = %d, %v; want 1", n, err)
	}
	var got string
	if err := d.QueryRow(`SELECT group_concat(change_id||'='||claimed_by, ' ') FROM (SELECT * FROM delivery_step_tasks ORDER BY change_id)`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "c1=new c3=old" {
		t.Fatalf("claims = %q; want c1=new c3=old", got)
	}
}

// Two sessions can hold a notice for the same step. The old session's notice
// of such a step expires and is dropped, and a notice nobody else holds moves
// to the new session.
func TestMoveStepNoticesMovesTheOldNoticeAndExpiresTheDuplicate(t *testing.T) {
	d := openDB(t)
	insertOwnedChange(t, d, "c1", "old", "open")
	insertStoredMessage(t, d, "m-old", "old")
	insertStoredMessage(t, d, "m-new", "new")
	insertStoredMessage(t, d, "m-solo", "old")
	insertStepTask(t, d, "c1", "review", "", `{"old":"m-old","new":"m-new"}`)
	insertStepTask(t, d, "c1", "merge", "", `{"old":"m-solo"}`)

	n, err := MoveStepNotices(d, "old", "new")
	if err != nil || n != 2 {
		t.Fatalf("MoveStepNotices = %d, %v; want 2 notices changed", n, err)
	}
	var got string
	if err := d.QueryRow(`SELECT group_concat(id||'='||state, ' ') FROM (SELECT * FROM messages ORDER BY id)`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "m-new=stored m-old=expired m-solo=stored" {
		t.Fatalf("messages = %q; want only the duplicate expired", got)
	}
	var notices string
	if err := d.QueryRow(`SELECT group_concat(notices, ' ') FROM (SELECT notices FROM delivery_step_tasks ORDER BY step)`).Scan(&notices); err != nil {
		t.Fatal(err)
	}
	if notices != `{"new":"m-solo"} {"new":"m-new"}` {
		t.Fatalf("notices = %q", notices)
	}
}
