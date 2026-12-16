package nodes

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	storedb "github.com/niparis/agent-net/internal/db"
	"github.com/niparis/agent-net/internal/db/dbtest"
	_ "modernc.org/sqlite"
)

var ctx = context.Background()

// recorder is a database that keeps the text of the statements it ran.
type recorder struct {
	*sql.DB
	ran []string
}

func (r *recorder) Exec(query string, args ...any) (sql.Result, error) {
	r.ran = append(r.ran, query)
	return r.DB.Exec(query, args...)
}

// newTestDB opens a temp store with the gateway's baseline schema, so the
// statements run against the real tables and never the real setup.
func newTestDB(t *testing.T) *recorder {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "nodes.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(storedb.Baseline()); err != nil {
		t.Fatal(err)
	}
	return &recorder{DB: db}
}

func exec(t *testing.T, db *recorder, query string, args ...any) {
	t.Helper()
	if _, err := db.DB.Exec(query, args...); err != nil {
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

func addNode(t *testing.T, db *recorder, id, hostname string) {
	t.Helper()
	exec(t, db, `INSERT INTO nodes (id,hostname,os,token_hash,created_at) VALUES (?,?,'linux',?,0)`, id, hostname, "t-"+id)
}

// Gateway tests and the statement observers tell statements apart by their
// first word, so neither sqlc's name line nor a section comment may reach the
// database.
func TestOnRunsStatementsFromTheirFirstWord(t *testing.T) {
	db := newTestDB(t)
	// The first statement under a section comment of queries.sql.
	if err := On(db).InsertEvent(ctx, InsertEventParams{Kind: "k"}); err != nil {
		t.Fatal(err)
	}
	if len(db.ran) != 1 || !strings.HasPrefix(db.ran[0], "INSERT INTO events") {
		t.Fatalf("ran %q", db.ran)
	}
}

func TestConfirmNodeTokenTakesTheStagedOrCurrentTokenOnly(t *testing.T) {
	db := newTestDB(t)
	addNode(t, db, "n1", "h1")
	exec(t, db, `UPDATE nodes SET pending_token_hash='next' WHERE id='n1'`)
	var got []string
	for _, hash := range []string{"other", "next", "next"} {
		n, err := On(db).ConfirmNodeToken(ctx, ConfirmNodeTokenParams{ID: "n1", Hash: hash})
		if err != nil {
			t.Fatal(err)
		}
		row, err := On(db).NodeByTokenHash(ctx, hash)
		got = append(got, fmt.Sprintf("%s|%d|%s|%v", hash, n, row.ID, err))
	}
	checkRows(t, got, []string{"other|0||sql: no rows in result set", "next|1|n1|<nil>", "next|1|n1|<nil>"})
}

func TestUnmarkedOutagesNamesTheMachine(t *testing.T) {
	db := newTestDB(t)
	addNode(t, db, "a", "host-a")
	addNode(t, db, "b", "host-b")
	addNode(t, db, "c", "")
	exec(t, db, `UPDATE nodes SET silence_dropped_at=5`)
	exec(t, db, `UPDATE nodes SET display_name='Named' WHERE id='a'`)
	rows, err := On(db).UnmarkedOutages(ctx, 5)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range rows {
		got = append(got, r.ID+"|"+r.Host)
	}
	checkRows(t, got, []string{"a|Named", "b|host-b", "c|c"})
}

// The rows already hold blobs, and SQLite keeps what is bound.
func TestMCPServerSpecAndToolsStayBlobs(t *testing.T) {
	db := newTestDB(t)
	addNode(t, db, "n1", "h1")
	if err := On(db).InsertMCPServer(ctx, InsertMCPServerParams{Name: "s", NodeID: "n1", Spec: []byte(`{}`), Tools: []byte(`[]`)}); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		var spec, tools string
		if err := db.QueryRow(`SELECT typeof(spec),typeof(tools) FROM mcp_servers`).Scan(&spec, &tools); err != nil || spec != "blob" || tools != "blob" {
			t.Fatalf("spec %s, tools %s, %v", spec, tools, err)
		}
	}
	check()
	if err := On(db).SetMCPReport(ctx, SetMCPReportParams{Name: "s", Health: "ok", Tools: []byte(`[]`)}); err != nil {
		t.Fatal(err)
	}
	check()
	row, err := On(db).MCPServer(ctx, "s")
	if err != nil || row.Hostname != "h1" || row.Spec != "{}" || row.Tools != "[]" || row.Health != "ok" {
		t.Fatalf("row %+v %v", row, err)
	}
}

func TestProjectsByNameIgnoresLetterCase(t *testing.T) {
	db := newTestDB(t)
	exec(t, db, `INSERT INTO projects (node_id,path,name,added_at,checked_at) VALUES ('n1','/b','Shop',0,0),('n1','/a','shop',0,0),('n1','/c','other',0,0),('n2','/d','shop',0,0)`)
	rows, err := On(db).ProjectsByName(ctx, ProjectsByNameParams{NodeID: "n1", Name: "SHOP"})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range rows {
		got = append(got, r.Path+"|"+r.Name)
	}
	checkRows(t, got, []string{"/a|shop", "/b|Shop"})
}

func TestQueryEventsByNodeGivesTheNewestOldestFirst(t *testing.T) {
	db := newTestDB(t)
	addNode(t, db, "n1", "h1")
	exec(t, db, `INSERT INTO sessions (id,node_id,harness,native_id,name,cwd,pid,status,delivery,last_seen)
		VALUES ('s1','n1','claude','x','x','/',0,'idle','',0),('s2','n2','claude','y','y','/',0,'idle','',0)`)
	exec(t, db, `INSERT INTO messages (id,conversation_id,sender,recipient,type,body,hop,idem_key,created_at,expires_at,state) VALUES ('m1','c','s2','s1','request','',0,'i',0,0,'stored')`)
	exec(t, db, `INSERT INTO events (at,kind,node_id,session_id,message_id) VALUES
		(1,'node.connected','n1','',''),(2,'session.new','','s1',''),(3,'msg.stored','','','m1'),(4,'node.connected','n2','','')`)
	list := func(f EventQuery) []string {
		evs, err := QueryEvents(db, f)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, e := range evs {
			got = append(got, e.Kind+"|"+e.Hostname)
		}
		return got
	}
	checkRows(t, list(EventQuery{NodeIDs: []string{"n1"}, Limit: 2}), []string{"session.new|", "msg.stored|"})
	checkRows(t, list(EventQuery{NodeIDs: []string{"n1"}, AfterID: 1, Limit: 1}), []string{"session.new|"})
	checkRows(t, list(EventQuery{Kind: "node", Limit: 10}), []string{"node.connected|h1", "node.connected|"})
}

func TestWorkerProjectCandidatesReadsTheFolderSources(t *testing.T) {
	db := newTestDB(t)
	exec(t, db, `INSERT INTO projects (node_id,path,name,added_at,checked_at,graph_excluded) VALUES ('n1','/p','p',0,0,2),('n1','/x','hidden',0,0,1)`)
	exec(t, db, `INSERT INTO charter_values (level,scope,attr,value,updated_at,updated_by) VALUES ('repo','charted','purpose','v',0,'owner')`)
	rows, err := WorkerProjectCandidates(db, false)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range rows {
		got = append(got, fmt.Sprintf("%s|%v|%s|%d", c.Name, c.Explicit, c.Root, c.GraphExcluded))
	}
	checkRows(t, got, []string{"charted|true||2", "p|false|/p|2"})
}

func TestNodeNameByHostnamePrefersTheReportedHostname(t *testing.T) {
	db := newTestDB(t)
	addNode(t, db, "a", "box")
	addNode(t, db, "b", "other")
	exec(t, db, `UPDATE nodes SET reported_hostname='Box', display_name='Desk' WHERE id='b'`)
	if name, err := On(db).NodeNameByHostname(ctx, "box"); err != nil || name != "Desk" {
		t.Fatalf("name = %q, %v; want Desk", name, err)
	}
	if _, err := On(db).NodeNameByHostname(ctx, "none"); err != sql.ErrNoRows {
		t.Fatalf("unknown host error = %v", err)
	}
}

func TestEnrolledNodeCountLeavesOutInvitedAndRemovedMachines(t *testing.T) {
	db := newTestDB(t)
	for _, id := range []string{"in", "invited", "gone"} {
		addNode(t, db, id, id)
	}
	exec(t, db, `UPDATE nodes SET state='invited' WHERE id='invited'`)
	exec(t, db, `UPDATE nodes SET removed=1 WHERE id='gone'`)
	var got []string
	for _, id := range []string{"in", "invited", "gone"} {
		n, err := On(db).EnrolledNodeCount(ctx, id)
		got = append(got, fmt.Sprintf("%s|%d|%v", id, n, err))
	}
	checkRows(t, got, []string{"in|1|<nil>", "invited|0|<nil>", "gone|0|<nil>"})
}
