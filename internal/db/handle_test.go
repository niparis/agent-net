package db

import (
	"context"
	"database/sql"
	"testing"

	"github.com/niparis/agent-net/internal/sqlitecache"
)

// statementRecorder stands in for *DB, *sql.Tx and the narrow handles. It keeps
// the statement and the arguments each plain method receives.
type statementRecorder struct {
	statement string
	args      []any
	calls     int
}

func (r *statementRecorder) Exec(query string, args ...any) (sql.Result, error) {
	r.record(query, args)
	return nil, nil
}

func (r *statementRecorder) Query(query string, args ...any) (*sql.Rows, error) {
	r.record(query, args)
	return nil, nil
}

func (r *statementRecorder) QueryRow(query string, args ...any) *sql.Row {
	r.record(query, args)
	return nil
}

func (r *statementRecorder) record(query string, args []any) {
	r.statement = query
	r.args = args
	r.calls++
}

// sqlcName is the comment line sqlc puts in front of every generated statement.
const sqlcName = "-- name: SaveNode :exec\n"

func TestOnStripsTheSqlcNameLine(t *testing.T) {
	r := &statementRecorder{}
	if _, err := On(r).ExecContext(context.Background(), sqlcName+"UPDATE nodes SET name = ?\n", "laptop"); err != nil {
		t.Fatal(err)
	}
	if want := "UPDATE nodes SET name = ?"; r.statement != want {
		t.Errorf("statement = %q, want %q", r.statement, want)
	}
	if len(r.args) != 1 || r.args[0] != "laptop" {
		t.Errorf("args = %v, want [laptop]", r.args)
	}
}

func TestOnForwardsQueriesWithoutTheNameLine(t *testing.T) {
	r := &statementRecorder{}
	h := On(r)
	h.QueryContext(context.Background(), sqlcName+"SELECT id FROM nodes\n")
	if want := "SELECT id FROM nodes"; r.statement != want {
		t.Errorf("Query got %q, want %q", r.statement, want)
	}
	h.QueryRowContext(context.Background(), sqlcName+"SELECT name FROM nodes WHERE id = ?\n", "n1")
	if want := "SELECT name FROM nodes WHERE id = ?"; r.statement != want {
		t.Errorf("QueryRow got %q, want %q", r.statement, want)
	}
	if r.calls != 2 {
		t.Errorf("calls = %d, want 2", r.calls)
	}
}

func TestOnTrimsWhitespaceAroundAStatementWithoutANameLine(t *testing.T) {
	r := &statementRecorder{}
	if _, err := On(r).ExecContext(context.Background(), "\n  DELETE FROM nodes  \n"); err != nil {
		t.Fatal(err)
	}
	if want := "DELETE FROM nodes"; r.statement != want {
		t.Errorf("statement = %q, want %q", r.statement, want)
	}
}

func TestOnRefusesToPrepare(t *testing.T) {
	r := &statementRecorder{}
	if _, err := On(r).PrepareContext(context.Background(), sqlcName+"SELECT 1"); err == nil {
		t.Fatal("PrepareContext returned no error")
	}
	if r.calls != 0 {
		t.Errorf("PrepareContext reached the handle %d time(s), want 0", r.calls)
	}
}

// contextRecorder also has the context methods, as *DB and *sql.Tx do.
type contextRecorder struct {
	statementRecorder
	ctxCalls int
}

func (r *contextRecorder) ExecContext(_ context.Context, query string, args ...any) (sql.Result, error) {
	r.ctxCalls++
	return r.Exec(query, args...)
}

func (r *contextRecorder) QueryContext(_ context.Context, query string, args ...any) (*sql.Rows, error) {
	r.ctxCalls++
	return r.Query(query, args...)
}

func (r *contextRecorder) QueryRowContext(_ context.Context, query string, args ...any) *sql.Row {
	r.ctxCalls++
	return r.QueryRow(query, args...)
}

// A context that records reads reaches the statement. Any other runs the plain
// method, which a wrapper may override.
func TestOnForwardsARecordingContext(t *testing.T) {
	r := &contextRecorder{}
	h := On(r)
	run := func(ctx context.Context) {
		h.ExecContext(ctx, sqlcName+"UPDATE nodes SET name = name\n")
		h.QueryContext(ctx, sqlcName+"SELECT id FROM nodes\n")
		h.QueryRowContext(ctx, sqlcName+"SELECT name FROM nodes\n")
	}
	run(context.Background())
	if r.ctxCalls != 0 || r.calls != 3 {
		t.Fatalf("without a recorder: %d context calls of %d, want 0 of 3", r.ctxCalls, r.calls)
	}
	run(sqlitecache.WithReadRecorder(context.Background(), sqlitecache.NewReadRecorder()))
	if r.ctxCalls != 3 || r.statement != "SELECT name FROM nodes" {
		t.Fatalf("with a recorder: %d context calls, last statement %q", r.ctxCalls, r.statement)
	}
}
