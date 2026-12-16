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

func TestGraphNodeKindPrefersAComponentOverAnAgent(t *testing.T) {
	_, db := newTestQueries(t)
	exec(t, db, `INSERT INTO agents(id,display_name,role,created_at,updated_at) VALUES('same','same','',0,0)`)
	exec(t, db, `INSERT INTO projects(node_id,path,name,added_at,checked_at) VALUES('n1','/work/same','same',0,0)`)
	exec(t, db, `INSERT INTO repos(id,display_name,created_at,updated_at,archived) VALUES('gated','gated',0,0,0)`)

	// A project wins over the agent of the same name.
	if kind, err := GraphNodeKind(db, "same"); err != nil || kind != "component" {
		t.Fatalf("project and agent = %q, %v; want component", kind, err)
	}
	if kind, err := GraphNodeKind(db, "gated"); err != nil || kind != "" {
		t.Fatalf("repo behind the gate = %q, %v; want empty", kind, err)
	}
	exec(t, db, `INSERT INTO gateway_state(key,value,updated_at) VALUES('graph_ref_gate','1',0)
		ON CONFLICT(key) DO UPDATE SET value='1'`)
	if kind, err := GraphNodeKind(db, "gated"); err != nil || kind != "component" {
		t.Fatalf("repo with the gate on = %q, %v; want component", kind, err)
	}
	if kind, err := GraphNodeKind(db, "unknown"); err != nil || kind != "" {
		t.Fatalf("unknown name = %q, %v; want empty", kind, err)
	}
}

func TestPlaceRowOfReadsTheWorkerOwnerAndBothPins(t *testing.T) {
	_, db := newTestQueries(t)
	exec(t, db, `INSERT INTO gateway_state(key,value,updated_at) VALUES('cto_session','cto-session',0)`)
	exec(t, db, `INSERT INTO sessions(id,node_id,harness,native_id,last_seen,online) VALUES
		('lead','n1','claude','n1',1,1),('caller','n1','claude','n2',1,1),('cto-session','n1','cto','n3',1,1)`)
	exec(t, db, `INSERT INTO agents(id,display_name,role,created_at,updated_at,lead_session) VALUES('a1','a1','',0,0,'lead')`)
	exec(t, db, `INSERT INTO repos(id,display_name,created_at,updated_at,lead_agent_id) VALUES('r1','Repo One',0,0,'a1')`)
	exec(t, db, `INSERT INTO sessions(id,node_id,harness,native_id,last_seen,online,worker,agent_id,repo_id) VALUES
		('w1','n1','claude','n4',2,1,'{"owner":"caller"}','a1','r1')`)

	row, err := PlaceRowOf(db, "w1")
	if err != nil {
		t.Fatal(err)
	}
	if !row.IsWorker || row.Worker != "caller" {
		t.Fatalf("worker = %v %q; want true caller", row.IsWorker, row.Worker)
	}
	if row.Agent != "a1" || row.Repo != "r1" || row.RepoName != "Repo One" || row.RepoLeadAgent != "a1" {
		t.Fatalf("place = %+v; want agent a1, Repo One led by a1", row)
	}
	if row.Pin != "lead" || row.RepoPin != "lead" || row.CTO != "cto-session" || row.CTOGone {
		t.Fatalf("pins = %+v; want both pins on lead and a live CTO", row)
	}
	if _, err := PlaceRowOf(db, "missing"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("missing session error = %v; want sql.ErrNoRows", err)
	}
}

func TestRepoTopsFollowsTheLeadColumn(t *testing.T) {
	_, db := newTestQueries(t)
	exec(t, db, `INSERT INTO repos(id,display_name,created_at,updated_at,lead_agent_id) VALUES
		('led','led',0,0,'a1'),('owner','owner',0,0,NULL),('cleared','cleared',0,0,'')`)

	tops, err := RepoTops(db)
	if err != nil {
		t.Fatal(err)
	}
	if tops["led"] != "a1" || tops["owner"] != "" || tops["cleared"] != "" {
		t.Fatalf("tops = %v; want led=a1 and the other two empty", tops)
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

func TestRepoMergerRegistrationIsReadCountedAndCleared(t *testing.T) {
	q, _ := newTestQueries(t)
	ctx := context.Background()
	if _, err := q.RepoMergerSession(ctx, "r"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unknown repo error = %v; want sql.ErrNoRows", err)
	}
	for _, session := range []string{"old", "new"} {
		if err := q.RegisterRepoMerger(ctx, RegisterRepoMergerParams{ID: "r", DisplayName: "r", MergerNode: "n", MergerSession: session}); err != nil {
			t.Fatal(err)
		}
	}
	previous, err := q.RepoMergerSession(ctx, "r")
	if err != nil || previous != "new" {
		t.Fatalf("merger = %q, %v", previous, err)
	}
	read := func() string {
		t.Helper()
		rows, err := q.ProjectMergers(ctx, "r")
		if err != nil {
			t.Fatal(err)
		}
		runs, err := q.SessionRunsMerger(ctx, "new")
		if err != nil {
			t.Fatal(err)
		}
		n, err := q.RegisteredMergerCount(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(rows, runs, n)
	}
	if got := read(); got != "[{r n new}] true 1" {
		t.Fatalf("registered = %s", got)
	}
	if err := q.ClearRepoMerger(ctx, "r"); err != nil {
		t.Fatal(err)
	}
	if got := read(); got != "[] false 0" {
		t.Fatalf("cleared = %s", got)
	}
	if err := q.SetRepoMerger(ctx, SetRepoMergerParams{ID: "r", MergerNode: "n2", MergerSession: "new"}); err != nil {
		t.Fatal(err)
	}
	if got := read(); got != "[{r n2 new}] true 1" {
		t.Fatalf("restored = %s", got)
	}
}

func TestMergerEdgesLeaveAcceptanceAndOtherOwnersAlone(t *testing.T) {
	q, db := newTestQueries(t)
	ctx := context.Background()
	exec(t, db, `INSERT INTO graph_edges(source,target,kind,mode,rule) VALUES
		('/delivery/merger','r','merges','m','rule'),('/delivery/caller','r','tests','',''),
		('/delivery/merger','r','accepts','',''),('someone','r','reviews','',''),('/delivery/merger','other','merges','','')`)

	steps, err := q.MergerStepEdges(ctx, "r")
	if err != nil || len(steps) != 1 || steps[0] != (MergerStepEdgesRow{Source: "/delivery/merger", Kind: "merges", Mode: "m", Rule: "rule"}) {
		t.Fatalf("merger steps = %+v, %v", steps, err)
	}
	routing, err := q.MergerRoutingEdges(ctx, "r")
	if err != nil || len(routing) != 2 {
		t.Fatalf("routing = %+v, %v", routing, err)
	}
	if err := q.DeleteMergerRoutingEdges(ctx, "r"); err != nil {
		t.Fatal(err)
	}
	for _, e := range routing {
		if err := q.RestoreEdge(ctx, RestoreEdgeParams(e)); err != nil {
			t.Fatal(err)
		}
	}
	if err := q.DeleteTargetEdges(ctx, DeleteTargetEdgesParams{Target: "r", Kind: "merges"}); err != nil {
		t.Fatal(err)
	}
	left, err := Value(db, `SELECT group_concat(target||':'||kind) FROM (SELECT target,kind FROM graph_edges ORDER BY target,kind)`)
	if err != nil || left != "other:merges,r:accepts,r:reviews,r:tests" {
		t.Fatalf("left = %q, %v", left, err)
	}
}

func TestInsertBotAgentKeepsAnExistingAgent(t *testing.T) {
	q, db := newTestQueries(t)
	for _, name := range []string{"first", "second"} {
		if err := q.InsertBotAgent(context.Background(), InsertBotAgentParams{ID: "app/as", DisplayName: name}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := Value(db, `SELECT display_name||'|'||role||'|'||tombstone FROM agents WHERE id='app/as'`)
	if err != nil || got != "first|bot|0" {
		t.Fatalf("agent = %q, %v", got, err)
	}
}
