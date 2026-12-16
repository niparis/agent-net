package org

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	storedb "github.com/niparis/agent-net/internal/db"
	"github.com/niparis/agent-net/internal/db/dbtest"
	_ "modernc.org/sqlite"
)

// newTestQueries opens a temp store with the gateway's baseline schema, so the
// generated statements run against the real tables and never the real setup.
func newTestQueries(t *testing.T) (*Queries, *sql.DB) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "org.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(storedb.Baseline()); err != nil {
		t.Fatal(err)
	}
	return New(db), db
}

func exec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

// checkRows compares multi-row output line by line, so a failure names the
// first row that differs.
func checkRows(t *testing.T, got, want []string) {
	t.Helper()
	g, w := strings.Join(got, "\n"), strings.Join(want, "\n")
	if g != w {
		t.Fatalf("rows differ: %s", dbtest.FirstDiff(g, w))
	}
}

func TestAgentScopeRowsKeepsAnAgentWithoutScopes(t *testing.T) {
	q, db := newTestQueries(t)
	exec(t, db, `INSERT INTO agents(id,display_name,role,created_at,updated_at) VALUES('a1','a1','',0,0),('a2','a2','',0,0)`)
	exec(t, db, `INSERT INTO node_scopes(node,kind,over_ref,note,set_by,set_at) VALUES('a1','merge','repo:x','why','owner',7)`)

	rows, err := q.AgentScopeRows(context.Background(), []string{"a1", "a2"})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range rows {
		got = append(got, fmt.Sprintf("%s|%s|%s|%s", r.ID, r.LeadSession, r.Kind, r.OverRef))
	}
	checkRows(t, got, []string{"a1||merge|repo:x", "a2|||"})

	// No ids must read nothing, not fail on an empty IN list.
	rows, err = q.AgentScopeRows(context.Background(), nil)
	if err != nil || len(rows) != 0 {
		t.Fatalf("no ids: %d rows, %v; want none", len(rows), err)
	}
}

func TestCharterValuesInScopesReadsOnlyTheNamedScopes(t *testing.T) {
	q, db := newTestQueries(t)
	exec(t, db, `INSERT INTO charter_values(level,scope,attr,value,updated_at,updated_by) VALUES
		('repo','alpha','purpose','Sells.','owner',0),
		('repo','beta','purpose','Bills.','owner',0),
		('agent','alpha','purpose','Reviews.','owner',0)`)

	rows, err := q.CharterValuesInScopes(context.Background(), CharterValuesInScopesParams{Level: "repo", Scopes: []string{"alpha", "beta"}})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range rows {
		got = append(got, r.Scope+"|"+r.Attr+"="+r.Value)
	}
	checkRows(t, got, []string{"alpha|purpose=Sells.", "beta|purpose=Bills."})

	// A preload of no scopes reads nothing without a round trip through NULL.
	rows, err = q.CharterValuesInScopes(context.Background(), CharterValuesInScopesParams{Level: "repo"})
	if err != nil || len(rows) != 0 {
		t.Fatalf("no scopes: %d rows, %v; want none", len(rows), err)
	}
}

func TestAgentLiveAndSessionWorkerScanAsBool(t *testing.T) {
	q, db := newTestQueries(t)
	exec(t, db, `INSERT INTO agents(id,display_name,role,created_at,updated_at,tombstone) VALUES('live','live','',0,0,0),('gone','gone','',0,0,1)`)
	exec(t, db, `INSERT INTO sessions(id,node_id,harness,native_id,last_seen,worker) VALUES('s1','n1','claude','n1',0,'w1'),('s2','n1','claude','n2',0,'')`)

	for _, tc := range []struct {
		id   string
		want bool
	}{{"live", true}, {"gone", false}, {"missing", false}} {
		got, err := q.AgentLive(context.Background(), tc.id)
		if err != nil || got != tc.want {
			t.Errorf("AgentLive(%q) = %v, %v; want %v", tc.id, got, err, tc.want)
		}
	}
	for _, tc := range []struct {
		id   string
		want bool
	}{{"s1", true}, {"s2", false}} {
		got, err := q.SessionWorker(context.Background(), tc.id)
		if err != nil || got != tc.want {
			t.Errorf("SessionWorker(%q) = %v, %v; want %v", tc.id, got, err, tc.want)
		}
	}
}

func TestStateValueAndPutState(t *testing.T) {
	_, db := newTestQueries(t)

	if v, ok, err := StateValue(db, "marker"); err != nil || ok || v != "" {
		t.Fatalf("missing key = %q, %v, %v; want empty, false, nil", v, ok, err)
	}
	if err := PutState(db, "marker", "one", 5); err != nil {
		t.Fatal(err)
	}
	if v, ok, err := StateValue(db, "marker"); err != nil || !ok || v != "one" {
		t.Fatalf("stored key = %q, %v, %v; want one, true, nil", v, ok, err)
	}
	if err := PutState(db, "marker", "two", 6); err != nil {
		t.Fatal(err)
	}
	if v, ok, err := StateValue(db, "marker"); err != nil || !ok || v != "two" {
		t.Fatalf("updated key = %q, %v, %v; want two, true, nil", v, ok, err)
	}
}

func TestSessionNameFallsBackToID(t *testing.T) {
	_, db := newTestQueries(t)
	exec(t, db, `INSERT INTO sessions(id,node_id,harness,native_id,last_seen,name) VALUES('s1','n1','claude','n1',0,''),('s2','n1','claude','n2',0,'Named')`)

	if name, err := SessionName(db, "s1"); err != nil || name != "s1" {
		t.Fatalf("unnamed session = %q, %v; want its ID", name, err)
	}
	if name, err := SessionName(db, "s2"); err != nil || name != "Named" {
		t.Fatalf("named session = %q, %v; want Named", name, err)
	}
	if _, err := SessionName(db, "missing"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("missing session error = %v; want sql.ErrNoRows", err)
	}
}
