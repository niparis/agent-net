package org

import (
	"context"
	"database/sql"
	"testing"
)

// A session that already merges another repo keeps the merger seat it holds,
// so a move cannot give it a second one.
func TestMoveRepoMergerLeavesAnExistingMergerSeat(t *testing.T) {
	q, db := newTestQueries(t)
	ctx := context.Background()
	exec(t, db, `INSERT INTO repos(id,display_name,created_at,updated_at,merger_session) VALUES('r','r',0,0,'old'),('other','other',0,0,'new')`)

	if err := q.MoveRepoMerger(ctx, MoveRepoMergerParams{NewSession: "new", OldSession: "old"}); err != nil {
		t.Fatal(err)
	}
	if got := mergerOf(t, db, "r"); got != "old" {
		t.Fatalf("repo r merger = %q; want old, because new already merges another repo", got)
	}

	exec(t, db, `UPDATE repos SET merger_session='' WHERE id='other'`)
	if err := q.MoveRepoMerger(ctx, MoveRepoMergerParams{NewSession: "new", OldSession: "old"}); err != nil {
		t.Fatal(err)
	}
	if got := mergerOf(t, db, "r"); got != "new" {
		t.Fatalf("repo r merger = %q; want new once new merges no repo", got)
	}
}

func TestMoveAgentLeadsReportsTheSeatsItMoved(t *testing.T) {
	q, db := newTestQueries(t)
	exec(t, db, `INSERT INTO agents(id,display_name,role,created_at,updated_at,lead_session) VALUES('a','a','',0,0,'old'),('b','b','',0,0,'old'),('c','c','',0,0,'other')`)

	n, err := q.MoveAgentLeads(context.Background(), MoveAgentLeadsParams{
		NewSession: sql.NullString{String: "new", Valid: true},
		OldSession: sql.NullString{String: "old", Valid: true},
	})
	if err != nil || n != 2 {
		t.Fatalf("MoveAgentLeads = %d, %v; want 2 seats moved", n, err)
	}
}

func mergerOf(t *testing.T, db interface {
	QueryRow(string, ...any) *sql.Row
}, repo string) string {
	t.Helper()
	var session string
	if err := db.QueryRow(`SELECT merger_session FROM repos WHERE id=?`, repo).Scan(&session); err != nil {
		t.Fatal(err)
	}
	return session
}
