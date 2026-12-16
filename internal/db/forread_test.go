package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"testing"

	"github.com/niparis/agent-net/internal/sqlitecache"
)

// Every way a load can run a statement through the view records it: the plain
// methods, sqlc's handle with a context of its own, and a transaction.
func TestForReadRecordsEveryStatementOfTheView(t *testing.T) {
	t.Parallel()
	var tables []string
	for _, table := range []string{"a", "b", "c", "e", "f", "g"} {
		tables = append(tables, `CREATE TABLE `+table+` (n INTEGER)`)
	}
	d := migratedDB(t, filepath.Join(t.TempDir(), "store.db"), tables)
	if err := d.Start(2, func(string, ...any) {}); err != nil {
		t.Fatal(err)
	}
	rec := sqlitecache.NewReadRecorder()
	q := ForRead(sqlitecache.WithReadRecorder(context.Background(), rec), d)
	read := func(rows *sql.Rows, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		rows.Close()
	}
	var n int
	read(q.Query(`SELECT n FROM a`))
	if err := q.QueryRow(`SELECT count(*) FROM b`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	read(On(q).QueryContext(context.Background(), `SELECT n FROM c`))
	if _, err := q.Exec(`INSERT INTO e(n) SELECT n FROM e`); err != nil {
		t.Fatal(err)
	}
	tx, err := q.Begin()
	if err != nil {
		t.Fatal(err)
	}
	read(tx.Query(`SELECT n FROM f`))
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	rtx, err := d.BeginReadContext(sqlitecache.WithReadRecorder(context.Background(), rec))
	if err != nil {
		t.Fatal(err)
	}
	read(rtx.Query(`SELECT n FROM g`))
	if err := rtx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if got, want := rec.Reads(), []string{"a", "b", "c", "e", "f", "g"}; !slices.Equal(got, want) {
		t.Errorf("reads = %v, want %v", got, want)
	}
}

// Without a recorder there is nothing to carry, and the handle is the one given.
func TestForReadWithoutARecorderIsTheHandleItself(t *testing.T) {
	t.Parallel()
	d := openTestDB(t, filepath.Join(t.TempDir(), "store.db"))
	if q := ForRead(context.Background(), d); q != Conn(d) {
		t.Errorf("ForRead gave %T, want the DB", q)
	}
}

// A read inside another one takes a view of the outer view. What it reads is
// its own, and it can still start a transaction.
func TestForReadOfAViewRecordsForTheInnerRead(t *testing.T) {
	t.Parallel()
	d := migratedDB(t, filepath.Join(t.TempDir(), "store.db"), []string{`CREATE TABLE a (n INTEGER)`})
	outer, inner := sqlitecache.NewReadRecorder(), sqlitecache.NewReadRecorder()
	q := ForRead(sqlitecache.WithReadRecorder(context.Background(), inner),
		ForRead(sqlitecache.WithReadRecorder(context.Background(), outer), d))
	tx, err := q.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT n FROM a`)
	if err != nil {
		t.Fatal(err)
	}
	rows.Close()
	if got := inner.Reads(); !slices.Equal(got, []string{"a"}) || len(outer.Reads()) != 0 {
		t.Errorf("inner read %v and outer %v, want a and nothing", got, outer.Reads())
	}
}
