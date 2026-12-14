package daemon

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// slice6AddedColumns is every column a database from an older version gains
// when it opens, in the order the migration adds them. The test keeps its own
// copy so dropping an entry from the production list fails here.
var slice6AddedColumns = []struct{ table, name, spec string }{
	{"claude_deliveries", "held_at", "held_at INTEGER NOT NULL DEFAULT 0"},
	{"claude_deliveries", "released_at", "released_at INTEGER NOT NULL DEFAULT 0"},
	{"claude_deliveries", "frame", "frame TEXT NOT NULL DEFAULT ''"},
	{"claude_deliveries", "reply_sock", "reply_sock TEXT NOT NULL DEFAULT ''"},
	{"claude_deliveries", "preview", "preview TEXT NOT NULL DEFAULT ''"},
	{"claude_deliveries", "frame_lines", "frame_lines INTEGER NOT NULL DEFAULT 0"},
	{"claude_deliveries", "frame_chars", "frame_chars INTEGER NOT NULL DEFAULT 0"},
	{"claude_deliveries", "frame_chars16", "frame_chars16 INTEGER NOT NULL DEFAULT 0"},
	{"claude_deliveries", "frame_hash", "frame_hash TEXT NOT NULL DEFAULT ''"},
	{"claude_deliveries", "held_entry", "held_entry TEXT NOT NULL DEFAULT ''"},
	{"cleanup_worktrees", "harness", "harness TEXT NOT NULL DEFAULT ''"},
	{"cleanup_worktrees", "retain_until", "retain_until INTEGER NOT NULL DEFAULT 0"},
	{"cleanup_worktrees", "dirty_logged_at", "dirty_logged_at INTEGER NOT NULL DEFAULT 0"},
	{"cleanup_worktrees", "retain_head", "retain_head TEXT NOT NULL DEFAULT ''"},
	{"cleanup_worktrees", "held_until", "held_until INTEGER NOT NULL DEFAULT 0"},
	{"charter_sent", "notes_hash", "notes_hash TEXT NOT NULL DEFAULT ''"},
	{"workers", "harness_ref", "harness_ref TEXT NOT NULL DEFAULT ''"},
	{"delivered", "state", "state TEXT NOT NULL DEFAULT 'delivered'"},
	{"workers", "run_generation", "run_generation INTEGER NOT NULL DEFAULT 0"},
	{"workers", "task_text", "task_text TEXT NOT NULL DEFAULT ''"},
	{"workers", "failure", "failure TEXT NOT NULL DEFAULT ''"},
	{"workers", "title", "title TEXT NOT NULL DEFAULT ''"},
	{"workers", "resumable", "resumable INTEGER NOT NULL DEFAULT 0"},
	{"workers", "reported", "reported INTEGER NOT NULL DEFAULT 0"},
	{"workers", "task_full", "task_full TEXT NOT NULL DEFAULT ''"},
	{"workers", "permissions", "permissions TEXT NOT NULL DEFAULT ''"},
	{"workers", "done_partial", "done_partial INTEGER NOT NULL DEFAULT 0"},
	{"workers", "continue_count", "continue_count INTEGER NOT NULL DEFAULT 0"},
	{"workers", "fix_count", "fix_count INTEGER NOT NULL DEFAULT 0"},
	{"workers", "continue_run", "continue_run INTEGER NOT NULL DEFAULT 0"},
	{"workers", "fix_run", "fix_run INTEGER NOT NULL DEFAULT 0"},
	{"workers", "pending_handback", "pending_handback INTEGER NOT NULL DEFAULT 0"},
	{"workers", "pending_partial", "pending_partial INTEGER NOT NULL DEFAULT 0"},
	{"workers", "difficulty_asked", "difficulty_asked TEXT NOT NULL DEFAULT ''"},
	{"workers", "difficulty_used", "difficulty_used TEXT NOT NULL DEFAULT ''"},
	{"workers", "touches", "touches TEXT NOT NULL DEFAULT ''"},
	{"workers", "auto_continue", "auto_continue INTEGER NOT NULL DEFAULT 1"},
	{"workers", "auto_continue_count", "auto_continue_count INTEGER NOT NULL DEFAULT 0"},
	{"workers", "auto_continue_run", "auto_continue_run INTEGER NOT NULL DEFAULT 0"},
	{"workers", "task_id", "task_id TEXT NOT NULL DEFAULT ''"},
	{"workers", "midrun_count", "midrun_count INTEGER NOT NULL DEFAULT 0"},
	{"workers", "midrun_run", "midrun_run INTEGER NOT NULL DEFAULT 0"},
	{"workers", "notice_since_request", "notice_since_request INTEGER NOT NULL DEFAULT 0"},
	{"workers", "change_id", "change_id TEXT NOT NULL DEFAULT ''"},
	{"workers", "fixes", "fixes TEXT NOT NULL DEFAULT ''"},
	{"workers", "run_evidence", "run_evidence TEXT NOT NULL DEFAULT 'null'"},
	{"workers", "midrun_seen", "midrun_seen INTEGER NOT NULL DEFAULT 0"},
	{"workers", "owner_name", "owner_name TEXT NOT NULL DEFAULT ''"},
	{"cto", "graph_after", "graph_after INTEGER NOT NULL DEFAULT 0"},
	{"cto", "claude_session_id", "claude_session_id TEXT NOT NULL DEFAULT ''"},
	{"cto", "claude_graph_after", "claude_graph_after INTEGER NOT NULL DEFAULT 0"},
	{"cto", "active_harness", "active_harness TEXT NOT NULL DEFAULT 'opencode'"},
	{"cto", "opencode_model", "opencode_model TEXT NOT NULL DEFAULT ''"},
	{"cto", "claude_model", "claude_model TEXT NOT NULL DEFAULT ''"},
	{"cto", "models_migrated", "models_migrated INTEGER NOT NULL DEFAULT 0"},
	{"cto", "models", "models TEXT NOT NULL DEFAULT ''"},
	{"cto", "active_model", "active_model TEXT NOT NULL DEFAULT ''"},
	{"cto", "conversations_migrated", "conversations_migrated INTEGER NOT NULL DEFAULT 0"},
	{"cto", "codex_model", "codex_model TEXT NOT NULL DEFAULT ''"},
	{"cto", "stopped_by_owner", "stopped_by_owner INTEGER NOT NULL DEFAULT 0"},
	{"cto", "running_at_stop", "running_at_stop TEXT NOT NULL DEFAULT ''"},
	{"cto_actions", "harness", "harness TEXT NOT NULL DEFAULT 'opencode'"},
	{"cto", "opencode_last_model", "opencode_last_model TEXT NOT NULL DEFAULT ''"},
	{"agy_main_sessions", "last_event", "last_event TEXT NOT NULL DEFAULT ''"},
	{"agy_main_sessions", "fully_idle", "fully_idle INTEGER NOT NULL DEFAULT 0"},
}

// openSlice6DB opens a throwaway database for the small SQL helpers.
func openSlice6DB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "probe.db"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db
}

func TestEnsureColumnsIdempotentAndAfterAdd(t *testing.T) {
	db := openSlice6DB(t)
	if _, err := db.Exec(`CREATE TABLE probe (id TEXT PRIMARY KEY, n INTEGER NOT NULL DEFAULT 0);
		INSERT INTO probe(id,n) VALUES('a',1)`); err != nil {
		t.Fatal(err)
	}
	cols := []columnMigration{
		{table: "probe", name: "n", spec: "n INTEGER NOT NULL DEFAULT 0", afterAdd: `UPDATE probe SET n=-1`},
		{table: "probe", name: "tag", spec: "tag TEXT NOT NULL DEFAULT ''", afterAdd: `UPDATE probe SET tag='set'`},
	}
	if added, err := ensureColumnSpec(db, "probe", "extra", "extra INTEGER NOT NULL DEFAULT 0"); err != nil || !added {
		t.Fatalf("first add: added=%t err=%v; want the column added", added, err)
	}
	if added, err := ensureColumnSpec(db, "probe", "extra", "extra INTEGER NOT NULL DEFAULT 0"); err != nil || added {
		t.Fatalf("second add: added=%t err=%v; want the column left alone", added, err)
	}

	if err := ensureColumns(db, cols); err != nil {
		t.Fatal(err)
	}
	var n int
	var tag string
	if err := db.QueryRow(`SELECT n, tag FROM probe WHERE id='a'`).Scan(&n, &tag); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("n=%d; want 1: an existing column must not run its backfill", n)
	}
	if tag != "set" {
		t.Fatalf("tag=%q; want \"set\" from the backfill", tag)
	}
	if _, err := db.Exec(`UPDATE probe SET tag='later'`); err != nil {
		t.Fatal(err)
	}
	if err := ensureColumns(db, cols); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT n, tag FROM probe WHERE id='a'`).Scan(&n, &tag); err != nil {
		t.Fatal(err)
	}
	if tag != "later" {
		t.Fatalf("tag=%q after a second run; want the backfill not to run again", tag)
	}
}

func TestScanWorkerRowRoundTripAndErrors(t *testing.T) {
	st, err := openState(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	complete := true
	want := workerRow{
		ID: "w_1", Harness: "claude", Project: "proj", Path: "/wt/w_1", Model: "fast", Owner: "s_owner", OwnerName: "Nicolas",
		NativeID: "n_1", SessionID: "s_1", PID: 11, PGID: 12, StartToken: "tok", StartedAt: time.Unix(0, 1_700_000_000_123_456_789),
		LastActive: time.Unix(0, 1_700_000_001_987_654_321), EndedReason: "done", Failure: "why", Resumable: true, Reported: true,
		MainPath: "/main", Worktree: "/wt/w_1", Branch: "agent-net/w_1", Base: "abc123", TaskMsg: "the task", TaskText: "task",
		Title: "a title", DoneStatus: "done", DonePartial: true, Ref: "ref", TaskFull: "the full task", Permissions: "sandboxed",
		Continue: 1, Fix: 2, ContinueRun: 3, FixRun: 4, AutoContinue: false, AutoContinueCount: 5, AutoContinueRun: 6,
		PendingHandback: true, PendingPartial: true, DifficultyAsked: "hard", DifficultyUsed: "easy", Touches: "a.go,b.go",
		TaskID: "t_1", MidrunCount: 7, MidrunRun: 8, NoticeSinceRequest: true, MidrunSeen: true, ChangeID: "ch_1", Fixes: "ch_0",
		RunGeneration: 9, Evidence: &protocol.WorkerEvidence{FilesChanged: 3, LinesChanged: -12, Complete: &complete, RunSeconds: 90, EarlyQuit: true},
	}
	if err := st.saveWorker(want); err != nil {
		t.Fatal(err)
	}
	got, ok, err := st.workerBySession("s_1")
	if err != nil || !ok {
		t.Fatalf("workerBySession: ok=%t err=%v", ok, err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("worker round trip:\n got %+v\nwant %+v", got, want)
	}
	rows, err := st.workers()
	if err != nil || len(rows) != 1 || !reflect.DeepEqual(rows[0], want) {
		t.Fatalf("workers: %+v, %v", rows, err)
	}
	branches, err := st.workerBranchesOf("s_owner", "proj")
	if err != nil || len(branches) != 1 || branches[0].Branch != want.Branch || branches[0].Worktree != want.Worktree || branches[0].Base != want.Base {
		t.Fatalf("workerBranchesOf: %+v, %v", branches, err)
	}

	// A row saved before startToken joined its fields may hold padded text.
	if _, err := st.db.Exec(`UPDATE workers SET start_token='  a   b  ' WHERE id='w_1'`); err != nil {
		t.Fatal(err)
	}
	if got, _, err := st.workerBySession("s_1"); err != nil || got.StartToken != "a b" {
		t.Fatalf("start_token=%q, %v; want the fields joined", got.StartToken, err)
	}

	if _, ok, err := st.workerBySession("missing"); err != nil || ok {
		t.Fatalf("missing session: ok=%t err=%v; want false, nil", ok, err)
	}

	if _, err := st.db.Exec(`UPDATE workers SET run_evidence='not json' WHERE id='w_1'`); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.workerBySession("s_1"); err == nil {
		t.Fatal("workerBySession accepted invalid run evidence")
	}
	if _, err := st.workers(); err == nil {
		t.Fatal("workers accepted invalid run evidence")
	}
}

func TestQueryMapAndQuerySliceRoundTripAndErrors(t *testing.T) {
	st, err := openState(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()

	activity, err := st.sessionActivity()
	if err != nil || activity == nil || len(activity) != 0 {
		t.Fatalf("empty activity: %+v, %v; want an empty non-nil map", activity, err)
	}
	announced, err := st.sessionAnnounced()
	if err != nil || announced == nil || len(announced) != 0 {
		t.Fatalf("empty announced: %+v, %v; want an empty non-nil map", announced, err)
	}
	sents, err := st.charterSents()
	if err != nil || sents == nil || len(sents) != 0 {
		t.Fatalf("empty charter sents: %+v, %v; want an empty non-nil map", sents, err)
	}
	stops, err := st.ownerStops()
	if err != nil || stops == nil || len(stops) != 0 {
		t.Fatalf("empty owner stops: %+v, %v; want an empty non-nil map", stops, err)
	}
	repairs, err := st.mcpRepairs()
	if err != nil || repairs == nil || len(repairs) != 0 {
		t.Fatalf("empty mcp repairs: %+v, %v; want an empty non-nil map", repairs, err)
	}

	at := time.Unix(1_700_000_000, 0)
	if err := st.saveSessionActivity("opencode", "n_at", at); err != nil {
		t.Fatal(err)
	}
	if err := st.saveSessionAnnounced("claude", "n_ann", at); err != nil {
		t.Fatal(err)
	}
	if err := st.saveCharterSent("s_ch", "charter_hash", "notes_hash"); err != nil {
		t.Fatal(err)
	}
	if err := st.saveOwnerStopped("claude", "n_stop", 1234); err != nil {
		t.Fatal(err)
	}
	if err := st.setMCPRestarted("n_rep", at); err != nil {
		t.Fatal(err)
	}
	if err := st.setMCPRepairPosted("n_rep", at); err != nil {
		t.Fatal(err)
	}

	if activity, err = st.sessionActivity(); err != nil || !activity[key("opencode", "n_at")].Equal(at) {
		t.Fatalf("activity: %+v, %v; want the saved time", activity, err)
	}
	if announced, err = st.sessionAnnounced(); err != nil || !announced[key("claude", "n_ann")] {
		t.Fatalf("announced: %+v, %v; want the saved session", announced, err)
	}
	if sents, err = st.charterSents(); err != nil || sents["s_ch"] != (charterSent{charter: "charter_hash", notes: "notes_hash"}) {
		t.Fatalf("charter sents: %+v, %v; want the saved hashes", sents, err)
	}
	if stops, err = st.ownerStops(); err != nil || stops[key("claude", "n_stop")] != 1234 {
		t.Fatalf("owner stops: %+v, %v; want the saved stop", stops, err)
	}
	if repairs, err = st.mcpRepairs(); err != nil || !repairs["n_rep"].posted || !repairs["n_rep"].restartedAt.Equal(at) {
		t.Fatalf("mcp repairs: %+v, %v; want the saved restart and notice", repairs, err)
	}

	first := workerRow{ID: "w_a", Harness: "claude", Project: "proj", Path: "/a", Model: "m", Owner: "s_o", OwnerName: "Owner",
		NativeID: "na", SessionID: "sa", PID: 1, PGID: 1, StartToken: "t", StartedAt: time.Unix(0, 10), LastActive: time.Unix(0, 20),
		MainPath: "/main", Worktree: "/a", Branch: "b_a", Base: "base"}
	second := workerRow{ID: "w_b", Harness: "claude", Project: "proj", Path: "/b", Model: "m", Owner: "s_o", OwnerName: "Owner",
		NativeID: "nb", SessionID: "sb", PID: 2, PGID: 2, StartToken: "t", StartedAt: time.Unix(0, 30), LastActive: time.Unix(0, 40),
		EndedReason: "done", MainPath: "/main", Worktree: "/b", Branch: "b_b", Base: "base"}
	if err := st.saveWorker(second); err != nil {
		t.Fatal(err)
	}
	if err := st.saveWorker(first); err != nil {
		t.Fatal(err)
	}
	workers, err := st.workers()
	if err != nil || len(workers) != 2 || workers[0].ID != "w_a" || workers[1].ID != "w_b" {
		t.Fatalf("workers: %+v, %v; want them ordered by started_at", workers, err)
	}
	cleanups, err := st.cleanupWorktrees("/main")
	if err != nil || len(cleanups) != 1 || cleanups[0].ID != "w_b" || cleanups[0].Harness != "claude" {
		t.Fatalf("cleanup worktrees: %+v, %v", cleanups, err)
	}
	branches, err := st.workerBranchesOf("s_o", "proj")
	if err != nil || len(branches) != 2 {
		t.Fatalf("worker branches: %+v, %v", branches, err)
	}

	if _, err := queryMap(st.db, `SELECT nope FROM mcp_repair`, func(scan func(...any) error) (string, int, error) {
		var k string
		var v int
		err := scan(&k, &v)
		return k, v, err
	}); err == nil {
		t.Fatal("queryMap accepted a bad query")
	}
	if _, err := querySlice(st.db, `SELECT nope FROM mcp_repair`, func(scan func(...any) error) (int, error) {
		var v int
		return v, scan(&v)
	}); err == nil {
		t.Fatal("querySlice accepted a bad query")
	}
}

// slice6Schema is every table column and its declared type, null rule, default
// and primary-key position, keyed by table and column.
func slice6Schema(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	tables, err := db.Query(`SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	defer tables.Close()
	var names []string
	for tables.Next() {
		var name string
		if err := tables.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := tables.Err(); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, table := range names {
		cols, err := db.Query(`SELECT name, type, "notnull", dflt_value, pk FROM pragma_table_info(?)`, table)
		if err != nil {
			t.Fatal(err)
		}
		for cols.Next() {
			var name, typ string
			var notnull, pk int
			var dflt sql.NullString
			if err := cols.Scan(&name, &typ, &notnull, &dflt, &pk); err != nil {
				cols.Close()
				t.Fatal(err)
			}
			out[table+"."+name] = fmt.Sprintf("%s|%d|%s|%d", typ, notnull, dflt.String, pk)
		}
		if err := cols.Err(); err != nil {
			cols.Close()
			t.Fatal(err)
		}
		cols.Close()
	}
	return out
}

func TestStateDatabaseFromAnOlderVersionKeepsItsSchema(t *testing.T) {
	fresh, err := openState(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	want := slice6Schema(t, fresh.db)
	fresh.close()

	template, err := stateTemplateBytes()
	if err != nil {
		t.Fatal(err)
	}
	writeState := func(t *testing.T) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "daemon.db"), template, 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	// A database that already has every column opens unchanged.
	fullDir := writeState(t)
	full, err := openState(fullDir)
	if err != nil {
		t.Fatal(err)
	}
	if got := slice6Schema(t, full.db); !reflect.DeepEqual(got, want) {
		t.Fatalf("a database with every column changed schema:\n got %v\nwant %v", got, want)
	}
	full.close()

	// A database from before any of these columns existed gains them all in
	// the same order, types and defaults as a new one.
	oldDir := writeState(t)
	old, err := sql.Open("sqlite", "file:"+filepath.Join(oldDir, "daemon.db"))
	if err != nil {
		t.Fatal(err)
	}
	old.SetMaxOpenConns(1)
	for _, col := range slice6AddedColumns {
		if _, err := old.Exec(`ALTER TABLE ` + col.table + ` DROP COLUMN ` + col.name); err != nil {
			old.Close()
			t.Fatalf("drop %s.%s: %v", col.table, col.name, err)
		}
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	migrated, err := openState(oldDir)
	if err != nil {
		t.Fatal(err)
	}
	defer migrated.close()
	if got := slice6Schema(t, migrated.db); !reflect.DeepEqual(got, want) {
		t.Fatalf("an old database did not end with a new database's schema:\n got %v\nwant %v", got, want)
	}

	// The re-added columns keep the exact order of the migration list.
	next := map[string]int{}
	for _, table := range []string{"claude_deliveries", "cleanup_worktrees", "charter_sent", "workers", "delivered", "cto", "cto_actions", "agy_main_sessions"} {
		rows, err := migrated.db.Query(`SELECT name FROM pragma_table_info(?)`, table)
		if err != nil {
			t.Fatal(err)
		}
		var order []string
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			order = append(order, name)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		rows.Close()
		at := map[string]int{}
		for i, name := range order {
			at[name] = i
		}
		for _, col := range slice6AddedColumns {
			if col.table != table {
				continue
			}
			pos, ok := at[col.name]
			if !ok {
				t.Fatalf("%s.%s was not added", table, col.name)
			}
			if prev, ok := next[table]; ok && pos < prev {
				t.Fatalf("%s.%s is out of migration order", table, col.name)
			}
			next[table] = pos
			if got := slice6ColumnSpec(t, migrated.db, table, col.name); got != col.spec {
				t.Fatalf("%s.%s = %q; want %q", table, col.name, got, col.spec)
			}
		}
	}
}

// slice6ColumnSpec renders one column the way the migration list writes it.
func slice6ColumnSpec(t *testing.T, db *sql.DB, table, name string) string {
	t.Helper()
	var typ string
	var notnull int
	var dflt sql.NullString
	if err := db.QueryRow(`SELECT type, "notnull", dflt_value FROM pragma_table_info(?) WHERE name=?`, table, name).
		Scan(&typ, &notnull, &dflt); err != nil {
		t.Fatal(err)
	}
	spec := name + " " + typ
	if notnull == 1 {
		spec += " NOT NULL"
	}
	if dflt.Valid {
		spec += " DEFAULT " + dflt.String
	}
	return spec
}
