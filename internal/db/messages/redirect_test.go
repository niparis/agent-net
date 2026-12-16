package messages

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
)

func insertRedirectRow(t *testing.T, db *sql.DB, id, sender, recipient, state string, expiresAt int64) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO messages(id,conversation_id,parent_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state)
		VALUES(?,?,'',?,?,'notification','body',0,?,0,?,?)`, id, "c-"+id, sender, recipient, "k-"+id, expiresAt, state); err != nil {
		t.Fatal(err)
	}
}

func recipientsOf(t *testing.T, db *sql.DB) string {
	t.Helper()
	rows, err := db.Query(`SELECT id, recipient FROM messages ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id, recipient string
		if err := rows.Scan(&id, &recipient); err != nil {
			t.Fatal(err)
		}
		out = append(out, id+"="+recipient)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(out, " ")
}

// A redirect moves only a message the session has not been given: held,
// stored, dispatched or failed. A delivered message stays with its recipient.
func TestRedirectUndeliveredMovesOnlyUndeliveredMessages(t *testing.T) {
	db := newTestDB(t)
	insertRedirectRow(t, db, "m1", "x", "old", "stored", 100)
	insertRedirectRow(t, db, "m2", "x", "old", "delivered", 100)
	insertRedirectRow(t, db, "m3", "x", "other", "held", 100)

	if n, err := RedirectUndelivered(db, "m1", "old", "new"); err != nil || n != 1 {
		t.Fatalf("redirect stored m1 = %d, %v; want 1", n, err)
	}
	if n, err := RedirectUndelivered(db, "m2", "old", "new"); err != nil || n != 0 {
		t.Fatalf("redirect delivered m2 = %d, %v; want 0", n, err)
	}
	if n, err := RedirectUndelivered(db, "m3", "old", "new"); err != nil || n != 0 {
		t.Fatalf("redirect m3 from the wrong recipient = %d, %v; want 0", n, err)
	}
	if got := recipientsOf(t, db); got != "m1=new m2=old m3=other" {
		t.Fatalf("recipients = %q", got)
	}

	to, redirected, err := RedirectState(db, "m1")
	if err != nil || to != "new" || redirected {
		t.Fatalf("RedirectState(m1) = %q, %v, %v; want new, false (no note was given)", to, redirected, err)
	}
	if _, _, err := RedirectState(db, "missing"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("RedirectState(missing) error = %v; want sql.ErrNoRows", err)
	}
}

func TestRedirectUndeliveredWithNoteRecordsTheNoteTheRecipientSees(t *testing.T) {
	db := newTestDB(t)
	insertRedirectRow(t, db, "m1", "x", "old", "stored", 100)

	if n, err := RedirectUndeliveredWithNote(db, "m1", "old", "new", "moved on"); err != nil || n != 1 {
		t.Fatalf("redirect with note = %d, %v; want 1", n, err)
	}
	note, err := RedirectNote(db, "m1")
	if err != nil || note != "moved on" {
		t.Fatalf("RedirectNote(m1) = %q, %v; want moved on", note, err)
	}
	to, redirected, err := RedirectState(db, "m1")
	if err != nil || to != "new" || !redirected {
		t.Fatalf("RedirectState(m1) = %q, %v, %v; want new, true", to, redirected, err)
	}
	if _, err := RedirectNote(db, "missing"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("RedirectNote(missing) error = %v; want sql.ErrNoRows", err)
	}
}

// A wake extends only undelivered messages that have not expired yet, and the
// senders it reports are the ones with such a message waiting.
func TestWakeExpiryAndStoredSendersFollowTheRecipientsQueue(t *testing.T) {
	db := newTestDB(t)
	q := New(db)
	ctx := context.Background()
	insertRedirectRow(t, db, "m1", "alice", "old", "stored", 100)
	insertRedirectRow(t, db, "m2", "bob", "old", "dispatched", 50)
	insertRedirectRow(t, db, "m3", "bob", "old", "delivered", 100)
	insertRedirectRow(t, db, "m4", "alice", "old", "stored", 5)
	insertRedirectRow(t, db, "m5", "alice", "old", "stored", 100)

	senders, err := q.StoredSenders(ctx, StoredSendersParams{Recipient: "old", Now: 10})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(senders)
	if got := fmt.Sprint(senders); got != "[alice]" {
		t.Fatalf("stored senders = %s; want [alice]", got)
	}

	if err := q.ExtendWakeExpiry(ctx, ExtendWakeExpiryParams{Until: 200, Recipient: "old", Now: 10}); err != nil {
		t.Fatal(err)
	}
	var expiries []string
	rows, err := db.Query(`SELECT id, expires_at FROM messages ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var at int64
		if err := rows.Scan(&id, &at); err != nil {
			t.Fatal(err)
		}
		expiries = append(expiries, fmt.Sprintf("%s=%d", id, at))
	}
	if got := strings.Join(expiries, " "); got != "m1=200 m2=200 m3=100 m4=5 m5=200" {
		t.Fatalf("expiries = %q; want undelivered unexpired rows at 200 and the rest unchanged", got)
	}

	if err := q.MoveUndeliveredRecipient(ctx, MoveUndeliveredRecipientParams{NewRecipient: "new", OldRecipient: "old"}); err != nil {
		t.Fatal(err)
	}
	if got := recipientsOf(t, db); got != "m1=new m2=new m3=old m4=new m5=new" {
		t.Fatalf("recipients after the move = %q; want the delivered row left behind", got)
	}
}
