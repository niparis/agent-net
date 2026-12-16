package sessions_test

import (
	"context"
	"database/sql"
	"slices"
	"testing"

	"github.com/niparis/agent-net/internal/db/sessions"
)

// recorder is a handle that wraps only the plain methods, as test hooks and the
// session store's narrow interfaces do.
type recorder struct{ ran []string }

func (r *recorder) Exec(query string, _ ...any) (sql.Result, error) {
	r.ran = append(r.ran, query)
	return nil, nil
}

func (r *recorder) Query(query string, _ ...any) (*sql.Rows, error) {
	r.ran = append(r.ran, query)
	return nil, sql.ErrConnDone
}

func TestOnRunsTheStatementTextThroughThePlainMethods(t *testing.T) {
	r := &recorder{}
	q := sessions.On(r)
	if err := q.DeleteSession(context.Background(), "s_1"); err != nil {
		t.Fatal(err)
	}
	if _, err := q.SessionsOfHarness(context.Background(), "owner"); err != sql.ErrConnDone {
		t.Fatalf("err = %v", err)
	}
	want := []string{"DELETE FROM sessions WHERE id = ?", "SELECT id FROM sessions WHERE harness=?"}
	if !slices.Equal(r.ran, want) {
		t.Fatalf("ran %q, want %q", r.ran, want)
	}
}
