package apps_test

import (
	"context"
	"database/sql"
	"slices"
	"testing"

	"github.com/niparis/agent-net/internal/db/apps"
)

// recorder is a handle that wraps only the plain methods, as the gateway's
// store and transactions do.
type recorder struct{ ran []string }

func (r *recorder) Exec(query string, _ ...any) (sql.Result, error) {
	r.ran = append(r.ran, query)
	return nil, nil
}

func (r *recorder) Query(query string, _ ...any) (*sql.Rows, error) {
	r.ran = append(r.ran, query)
	return nil, sql.ErrConnDone
}

// TestOnRunsTheStatementsWithoutTheNameLine pins what the gateway relies on: a
// token statement goes through the plain method, so the store's read routing
// still sees it, and its text carries no sqlc "-- name:" line.
func TestOnRunsTheStatementsWithoutTheNameLine(t *testing.T) {
	r := &recorder{}
	q := apps.On(r)
	if _, err := q.IssueFamilyToken(context.Background(), apps.IssueFamilyTokenParams{}); err != nil {
		t.Fatal(err)
	}
	if err := q.TrimAccessTokens(context.Background(), "app_1"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"INSERT INTO app_tokens (hash, app_id, type, expires_at, created_at, family_id, purpose) SELECT ?, id, ?, ?, ?, ?, ? FROM apps WHERE id = ? AND revoked_at IS NULL AND state = 'approved'",
		"DELETE FROM app_tokens WHERE hash IN (SELECT t.hash FROM app_tokens t WHERE t.app_id=? AND t.type='access' ORDER BY t.created_at DESC, t.rowid DESC LIMIT -1 OFFSET 20)",
	}
	if !slices.Equal(r.ran, want) {
		t.Fatalf("ran %q, want %q", r.ran, want)
	}
}
