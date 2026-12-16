package transfer_test

import (
	"context"
	"database/sql"
	"slices"
	"testing"

	"github.com/niparis/agent-net/internal/db/transfer"
)

// recorder is a handle that wraps only the plain methods, as the service's
// database does.
type recorder struct{ ran []string }

func (r *recorder) Exec(query string, _ ...any) (sql.Result, error) {
	r.ran = append(r.ran, query)
	return nil, nil
}

func (r *recorder) Query(query string, _ ...any) (*sql.Rows, error) {
	r.ran = append(r.ran, query)
	return nil, sql.ErrConnDone
}

// TestOnRunsTheStatementsWithoutTheNameLine pins what the service relies on: a
// statement goes through the plain method, its text carries no sqlc "-- name:"
// line, and the names of a find become one placeholder each.
func TestOnRunsTheStatementsWithoutTheNameLine(t *testing.T) {
	r := &recorder{}
	q := transfer.On(r)
	if err := q.InsertTransfer(context.Background(), transfer.InsertTransferParams{}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.FindTransfers(context.Background(), transfer.FindTransfersParams{Receiver: "n_1", Names: []string{"a.txt", "b.txt"}}); err != sql.ErrConnDone {
		t.Fatalf("err = %v", err)
	}
	want := []string{
		"INSERT INTO transfers\n\t(id, sender, receiver, name, size, sha256, part_size, parts, created_at, expires_at, finished_at)\n\tVALUES (?,?,?,?,?,?,?,?,?,?,0)",
		"SELECT id, sender, receiver, name, size, sha256, part_size, parts, created_at, expires_at, finished_at FROM transfers\n\tWHERE receiver = ? AND finished_at <> 0 AND name IN (?,?) ORDER BY created_at",
	}
	if !slices.Equal(r.ran, want) {
		t.Fatalf("ran %q, want %q", r.ran, want)
	}
}
