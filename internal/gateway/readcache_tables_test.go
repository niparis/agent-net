package gateway

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/sqlitecache"
)

// richAgentID is the session of richReadStore that the agent read is about.
const richAgentID = "s_readcase"

// richReadStore is a store whose cached reads take every branch: sessions with
// charters, edges, a loop, a failed model, a request that waits for a reply.
func richReadStore(t *testing.T) *Store {
	t.Helper()
	s, node, oc1, oc2, _ := policyFixture(t)
	if err := s.RecordModelFailure(node, "opencode", "deepseek/deepseek-v4.1-flash"); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordModelSuccess(node, "opencode", "sol/sol-6.1"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetCharter("cogforge", "purpose", "build things", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetEdge(protocol.Edge{From: "cogforge", To: "other", Kind: "depends"}, "owner"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WriteSettings([]SettingsChange{{Key: "loop.every", Level: "repo", Scope: "cogforge", Value: settingValue(`"4h"`)}}, "owner", "t"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.StoreMessage(protocol.MsgSend{Sender: oc1, Recipient: oc2, Body: "question", Type: protocol.TypeRequest}); err != nil {
		t.Fatal(err)
	}
	// A session of a fixed ID, for the reads of one agent.
	if _, err := s.UpsertSession(node, protocol.SessionInfo{SessionID: richAgentID, Harness: "opencode", NativeID: "rc",
		Name: "rc", Cwd: "/w/rc", Repo: protocol.RepoInfo{Project: "cogforge"}}); err != nil {
		t.Fatal(err)
	}
	// A finished run, so the worker log looks up its assessment and notice.
	if err := s.RecordWorkerRun(protocol.WorkerRun{NodeID: node, SessionID: oc1, Harness: "opencode", Model: "p/m",
		Outcome: protocol.OutcomeComplete, EndedAt: s.now().Unix(), Caller: oc2, Difficulty: "hard"}); err != nil {
		t.Fatal(err)
	}
	return s
}

// observed runs f and returns the tables and the table.column names its
// statements read, and the statements the connector could not describe.
func observed(t *testing.T, s *Store, f func()) (reads, cols map[string]bool, unknown []string) {
	t.Helper()
	reads, cols = map[string]bool{}, map[string]bool{}
	s.connector.SetObserver(func(st sqlitecache.Statement) {
		if !st.Known {
			unknown = append(unknown, st.Query)
		}
		for _, r := range st.Reads {
			reads[r] = true
		}
		for _, c := range st.ReadColumns {
			cols[c] = true
		}
	})
	defer s.connector.SetObserver(nil)
	f()
	return reads, cols, unknown
}

// undeclared returns the reads that keys do not name. A table read through some
// columns is named by the table or by each column. A table read through no
// column (a count of rows) is named by any key of the table: rows are counted by
// the table's inserts and deletes, which every key sees.
func undeclared(keys []string, reads, cols map[string]bool) []string {
	have := map[string]bool{}
	for _, k := range keys {
		have[k] = true
	}
	colsOf := map[string][]string{}
	for c := range cols {
		tbl, col, _ := strings.Cut(c, ".")
		colsOf[tbl] = append(colsOf[tbl], col)
	}
	var missing []string
	for tbl := range reads {
		if have[tbl] {
			continue
		}
		if len(colsOf[tbl]) == 0 {
			named := false
			for _, k := range keys {
				if strings.HasPrefix(k, tbl+".") {
					named = true
				}
			}
			if !named {
				missing = append(missing, tbl)
			}
			continue
		}
		for _, col := range colsOf[tbl] {
			if !have[tbl+"."+col] {
				missing = append(missing, tbl+"."+col)
			}
		}
	}
	sort.Strings(missing)
	return missing
}

// The stamps rest on the connector placing every write. A trigger or a foreign
// key action writes a table the statement does not name; the schema must not
// hide a view or an action the connector cannot see.
func TestSchemaHasNoWritesTheConnectorMisses(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	var views int
	if err := s.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='view'`).Scan(&views); err != nil || views != 0 {
		t.Fatalf("%d views (%v): a write through a view may change tables the row count does not show", views, err)
	}
	var fk int
	if err := s.db.QueryRow(`PRAGMA foreign_keys`).Scan(&fk); err != nil || fk != 0 {
		t.Fatalf("foreign_keys is %d (%v): actions write tables a statement does not name", fk, err)
	}
}

// jsonColumns are the columns that hold JSON, which the reads decode or a
// CHECK constraint validates.
var jsonColumns = map[string]string{"options": "[]", "origin": "{}", "fields": "{}", "reasons": "[]", "capabilities": "[]", "evidence": "[]"}

// checkedColumns are the table.column values a CHECK constraint accepts, for the
// columns the generic row cannot guess.
var checkedColumns = map[string]string{"delivery_changes.state": "open", "worker_runs.early_quit": "0"}

// rowFor inserts a row with fresh values into table. The values are not
// meaningful; they only have to be accepted.
func rowFor(s *Store, table string, n int) error {
	rows, err := s.db.Query(`SELECT name, type, pk FROM pragma_table_info(?)`, table)
	if err != nil {
		return err
	}
	var cols, marks []string
	var args []any
	var pks int
	type col struct {
		name, typ string
		pk        int
	}
	var all []col
	for rows.Next() {
		var c col
		if err := rows.Scan(&c.name, &c.typ, &c.pk); err != nil {
			rows.Close()
			return err
		}
		if c.pk > 0 {
			pks++
		}
		all = append(all, c)
	}
	rows.Close()
	for _, c := range all {
		typ := strings.ToUpper(c.typ)
		if c.pk == 1 && pks == 1 && typ == "INTEGER" {
			continue // the row id
		}
		cols = append(cols, `"`+c.name+`"`)
		marks = append(marks, "?")
		switch {
		case jsonColumns[c.name] != "":
			args = append(args, jsonColumns[c.name])
		case checkedColumns[table+"."+c.name] != "":
			args = append(args, checkedColumns[table+"."+c.name])
		case strings.Contains(typ, "INT") || strings.Contains(typ, "BOOL") || strings.Contains(typ, "REAL"):
			args = append(args, n)
		default:
			args = append(args, fmt.Sprintf("zz%d", n))
		}
	}
	_, err = s.db.Exec(`INSERT INTO "`+table+`"(`+strings.Join(cols, ",")+`) VALUES(`+strings.Join(marks, ",")+`)`, args...)
	return err
}

// writeKey changes what a key names: a table gets a row, and a table.column gets
// a changed value in its rows (a value that did not change moves no column, see
// sqlitecache.Stamp).
func writeKey(t *testing.T, s *Store, key string, n int) {
	t.Helper()
	tbl, col, dotted := strings.Cut(key, ".")
	if !dotted {
		writeTo(t, s, key, n)
		return
	}
	before := s.connector.Stamp(key)
	if q, ok := writeColumnSQL[key]; ok {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatalf("write to %s: %v. Fix its statement in writeColumnSQL.", key, err)
		}
		if s.connector.Stamp(key) == before {
			t.Fatalf("a write that changed %s did not move its stamp", key)
		}
		return
	}
	q := fmt.Sprintf(`UPDATE "%[1]s" SET "%[2]s" = CASE WHEN typeof("%[2]s") IN ('integer','real') THEN "%[2]s"+1 ELSE coalesce("%[2]s",'')||'probe' END`, tbl, col)
	if _, err := s.db.Exec(q); err != nil {
		t.Fatalf("write to %s: %v", key, err)
	}
	if s.connector.Stamp(key) == before {
		t.Fatalf("a write that changed %s did not move its stamp", key)
	}
}

// writeRow is how the tests change a table. A table the generic row does not
// fit has its own statement here.
var writeRowSQL = map[string]string{
	"gateway_state":  `INSERT INTO gateway_state(key,value) VALUES('settings_revision','99') ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
	"setting_values": `INSERT INTO setting_values(key,level,scope,item,value,revision) VALUES('probe','repo','probe','','"x"',1)`,
	"charter_values": `INSERT INTO charter_values(level,scope,attr,value,updated_at,updated_by) VALUES('global','','probe','x',1,'t')`,
	"apps":           `INSERT INTO apps(id,name,kind,client_id,client_name,created_at) VALUES('app_probe','probe','bot','c','c',1)`,
}

// writeColumnSQL is how the tests change a column the generic update cannot.
// A trigger refuses the tombstone of an agent that owns or leads a repo, and a
// tombstoned agent cannot own one afterwards, so a new row stands in.
var writeColumnSQL = map[string]string{
	// Each repo has a merger of its own.
	"repos.merger_session": `UPDATE repos SET merger_session = id`,
	"agents.tombstone":     `INSERT INTO agents(id,display_name,role,created_at,updated_at,tombstone) VALUES('probe_tombstone','probe','',1,1,1)`,
}

func writeTo(t *testing.T, s *Store, table string, n int) {
	t.Helper()
	before := s.connector.Stamp(table)
	var err error
	if q, ok := writeRowSQL[table]; ok {
		_, err = s.db.Exec(q)
	} else {
		err = rowFor(s, table, 1000+n)
	}
	if err != nil {
		t.Fatalf("write to %s: %v. Add a statement for it to writeRowSQL.", table, err)
	}
	if s.connector.Stamp(table) == before {
		t.Fatalf("a write to %s did not move its stamp", table)
	}
}

// statements counts the statements f ran. A read that is served from the
// cache runs none.
func statements(s *Store, f func()) int {
	n := 0
	s.connector.SetObserver(func(sqlitecache.Statement) { n++ })
	defer s.connector.SetObserver(nil)
	f()
	return n
}

// keysOf runs c cold and returns the keys its value is kept under.
func keysOf(t *testing.T, s *Store, c recordedCase) []string {
	t.Helper()
	s.rc = readCache{}
	rec := sqlitecache.NewReadRecorder()
	if err := c.run(sqlitecache.WithReadRecorder(context.Background(), rec), s); err != nil {
		t.Fatal(err)
	}
	return rec.Keys(columnKeyTables)
}

// The reads that did not pay for a cache run their statements on every call.
func TestRareReadsAreNotKept(t *testing.T) {
	t.Parallel()
	s := richReadStore(t)
	for name, run := range map[string]func(){
		"visible graph": func() { s.visibleGraph(false) },
		"agent":         func() { s.Agent(richAgentID) },
		"worker log":    func() { s.WorkerLog(200) },
	} {
		s.rc = readCache{}
		run()
		for key := range s.rc.m {
			if kind, _, _ := strings.Cut(key, "|"); kind == "visible" || kind == "agent" || kind == "worker_log" {
				t.Errorf("%s kept %q", name, key)
			}
		}
	}
}

// The read cases leave out the change list, which needs changes to list.
func TestCachedReadsAreInvalidatedByEveryKeyTheyAreKeptUnder(t *testing.T) {
	t.Parallel()
	for _, c := range recordedCases()[:4] {
		c := c
		t.Run(c.name, func(t *testing.T) {
			parent := t
			var s *Store
			run := func() { c.do(s) }
			// keys reads cold and gives what the read is now kept under.
			keys := func() []string { return keysOf(t, s, c) }
			s = richReadStore(t)
			all := keys()
			if n := statements(s, run); n != 0 {
				t.Fatalf("the second read ran %d statements: it is not kept", n)
			}
			for i, key := range all {
				i, key := i, key
				t.Run(key, func(t *testing.T) {
					// The writes pile up, and can change which statements the
					// load runs. A key it no longer reads gets a new store.
					if !slices.Contains(keys(), key) {
						s = richReadStore(parent)
						keys()
					}
					writeKey(t, s, key, i)
					if n := statements(s, run); n == 0 {
						t.Errorf("a write to %s did not make the read load again", key)
					}
					// And it is kept again.
					if n := statements(s, run); n != 0 {
						t.Errorf("after the write to %s the read was not kept (%d statements)", key, n)
					}
				})
			}
		})
	}
}

// What the gateway writes all day does not touch the reads that do not use it.
func TestCachedReadsSurviveWritesToOtherTables(t *testing.T) {
	t.Parallel()
	s := richReadStore(t)
	reads := recordedCases()[:3]
	// keysOf empties the cache to read the keys cold, so the keys come first.
	busy := []string{"events", "deliveries", "delivery_evidence", "worker_runs", "session_wakes"}
	for _, c := range reads {
		for _, key := range keysOf(t, s, c) {
			if tbl, _, _ := strings.Cut(key, "."); slices.Contains(busy, tbl) {
				t.Errorf("%s is kept under %s, a table that the other screens write", c.name, key)
			}
		}
	}
	for _, c := range reads {
		c.do(s)
	}
	// An acknowledgement writes deliveries, messages and events.
	var msgID string
	if err := s.db.QueryRow(`SELECT id FROM messages LIMIT 1`).Scan(&msgID); err != nil {
		t.Fatal(err)
	}
	graphOnly := reads[:2]
	for i := 0; i < 3; i++ {
		if _, _, err := s.ApplyDeliveryReport(msgID, []string{protocol.StateDispatched, protocol.StateDelivered, protocol.StateDispatched}[i], "t"); err != nil {
			t.Fatal(err)
		}
		s.Event("bench.event", "", "", "", "x")
		for _, c := range graphOnly {
			if n := statements(s, func() { c.do(s) }); n != 0 {
				t.Fatalf("%s loaded again after an acknowledgement (%d statements)", c.name, n)
			}
		}
	}
}

// A session.upsert rewrites the status and the last_seen of a session on every
// report. The graph shows four columns of sessions, so a report that changes
// none of them keeps the graph, and the agent list (which shows the status)
// loads again.
func TestCachedGraphSurvivesAnUpsertThatChangesNoGraphColumn(t *testing.T) {
	t.Parallel()
	s := richReadStore(t)
	graph, agents := recordedCases()[1], recordedCases()[2]
	graph.do(s)
	agents.do(s)
	in := protocol.SessionInfo{Harness: "opencode", NativeID: "a", Name: "a", Cwd: "/w/a", Status: "busy",
		Repo: protocol.RepoInfo{Project: "cogforge"}}
	node := mustNodeID(t, s)
	if _, err := s.UpsertSession(node, in); err != nil {
		t.Fatal(err)
	}
	if n := statements(s, func() { graph.do(s) }); n != 0 {
		t.Fatalf("the graph loaded again after an upsert that changed no graph column (%d statements)", n)
	}
	if n := statements(s, func() { agents.do(s) }); n == 0 {
		t.Fatal("the agent list was kept after an upsert that changed its status")
	}
}

// The same report with a new repo root changes a graph column: the graph loads
// again, and so does the graph after a new session.
func TestCachedGraphReloadsWhenASessionChangesItsRepoOrIsNew(t *testing.T) {
	t.Parallel()
	s := richReadStore(t)
	graph := recordedCases()[1]
	graph.do(s)
	node := mustNodeID(t, s)
	if _, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "opencode", NativeID: "a", Name: "a", Cwd: "/w/a",
		Repo: protocol.RepoInfo{Project: "cogforge", Root: "/w/a"}}); err != nil {
		t.Fatal(err)
	}
	if n := statements(s, func() { graph.do(s) }); n == 0 {
		t.Fatal("the graph was kept after a session changed its repo root")
	}
	graph.do(s)
	if _, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "opencode", NativeID: "new", Name: "new", Cwd: "/w/new",
		Repo: protocol.RepoInfo{Project: "fresh"}}); err != nil {
		t.Fatal(err)
	}
	if n := statements(s, func() { graph.do(s) }); n == 0 {
		t.Fatal("the graph was kept after a new session")
	}
}

// A write to a column the graph does not read leaves the graph alone.
func TestCachedGraphSurvivesWritesToOtherColumnsOfSessions(t *testing.T) {
	t.Parallel()
	s := richReadStore(t)
	graph := recordedCases()[1]
	graph.do(s)
	if _, err := s.db.Exec(`UPDATE sessions SET last_seen = last_seen + 1, status = 'idle'`); err != nil {
		t.Fatal(err)
	}
	if n := statements(s, func() { graph.do(s) }); n != 0 {
		t.Fatalf("the graph loaded again after a write to last_seen and status (%d statements)", n)
	}
}

func mustNodeID(t *testing.T, s *Store) string {
	t.Helper()
	var node string
	if err := s.db.QueryRow(`SELECT id FROM nodes LIMIT 1`).Scan(&node); err != nil {
		t.Fatal(err)
	}
	return node
}
