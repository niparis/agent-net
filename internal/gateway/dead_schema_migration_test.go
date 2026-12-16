package gateway

import (
	"database/sql"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// deadSchemaVersion is the migration that drops the tables and columns no code
// reads or writes any more.
const deadSchemaVersion = 280

// deadTables and deadColumns are what migration 280 drops.
var deadTables = []string{
	"setting_history", "charter_drafts", "graph_history", "member_blocked_notices",
	"project_bar_rules", "standing_orders", "standing_orders_fts", "standing_order_history",
}

var deadColumns = map[string][]string{
	"repos":               {"settings_token", "bar_next"},
	"agents":              {"settings_token", "lead_level"},
	"worker_starts":       {"brief_hash", "legacy_ref", "not_attempted_at", "owner_choice", "task_key"},
	"oauth_pending":       {"browser_expires_at", "browser_hash"},
	"friction":            {"digest_id"},
	"messages":            {"handed_off_by", "reminded"},
	"delivery_step_tasks": {"last_notice_due_at", "stuck_notified", "waiting_at", "waiting_reason", "waiting_until"},
	"delivery_changes":    {"risk", "sensitive_path"},
	"worker_runs": {"offered_at", "rate_asked", "struggle_capped", "struggle_env", "struggle_exploration",
		"struggle_failed", "struggle_repeats", "struggle_retries", "struggle_top", "struggle_trace"},
	"sessions":       {"rate_asked", "rate_offered_at"},
	"graph_outcomes": {"overruled", "redirect_to"},
}

// before280 is the steps of a gateway at schema version 279.
func before280() []string { return migrations[:deadSchemaVersion-1-baselineSchemaVersion] }

func tableColumns(t *testing.T, db *sql.DB, table string) []string {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			t.Fatal(err)
		}
		cols = append(cols, c)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	sort.Strings(cols)
	return cols
}

func hasTable(t *testing.T, db *sql.DB, name string) bool {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n > 0
}

// A store upgraded from 279 has none of the dead tables or columns, keeps its
// rows and the settings revision, and has the schema of a store made new.
func TestMigration280DropsTheDeadSchema(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "gateway.db")
	old, err := openStoreWith(path, storeOpen{migrations: before280()})
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range deadTables {
		if !hasTable(t, old.db.w, table) {
			t.Fatalf("the 279 fixture has no table %s: the list of dead tables is wrong", table)
		}
	}
	for table, cols := range deadColumns {
		have := strings.Join(tableColumns(t, old.db.w, table), " ")
		for _, c := range cols {
			if !strings.Contains(" "+have+" ", " "+c+" ") {
				t.Fatalf("the 279 fixture has no column %s.%s: the list of dead columns is wrong", table, c)
			}
		}
	}
	node, _, err := old.CreateNode("kept", "linux")
	if err != nil {
		t.Fatal(err)
	}
	// The settings revision of an old file lives in the history table until a
	// settings write copies it to gateway_state.
	if _, err := old.db.Exec(`INSERT INTO setting_history(revision,seq,key,level,scope,item,old_value,new_value,actor,reason,cause,at) VALUES(41,1,'old','network','network','',NULL,'true','owner','legacy','write',0)`); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := OpenStore(path)
	if err != nil {
		t.Fatalf("upgrade from 279: %v", err)
	}
	defer s.Close()
	if v, err := s.SchemaVersion(); err != nil || v != deadSchemaVersion {
		t.Fatalf("schema version = %d, %v; want %d", v, err, deadSchemaVersion)
	}
	for _, table := range deadTables {
		if hasTable(t, s.db.w, table) {
			t.Errorf("table %s is still there", table)
		}
	}
	for table, cols := range deadColumns {
		have := " " + strings.Join(tableColumns(t, s.db.w, table), " ") + " "
		for _, c := range cols {
			if strings.Contains(have, " "+c+" ") {
				t.Errorf("column %s.%s is still there", table, c)
			}
		}
	}
	var hostname string
	if err := s.db.QueryRow(`SELECT hostname FROM nodes WHERE id=?`, node).Scan(&hostname); err != nil || hostname != "kept" {
		t.Fatalf("node after the upgrade = %q, %v; want the row kept", hostname, err)
	}
	var revision string
	if err := s.db.QueryRow(`SELECT value FROM gateway_state WHERE key='settings_revision'`).Scan(&revision); err != nil || revision != "41" {
		t.Fatalf("settings_revision = %q, %v; want 41 from the old history", revision, err)
	}

	fresh, err := openStore(filepath.Join(t.TempDir(), "fresh.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	if got, want := schemaListing(t, s.db.w), schemaListing(t, fresh.db.w); got != want {
		t.Fatalf("an upgraded store differs from a new one:\n%s", firstDiff(got, want))
	}
}

// The merger_removed trigger wrote a settings revision into the history table.
// It now bumps the gateway_state row that every settings read uses.
func TestMergerRemovedBumpsTheSettingsRevision(t *testing.T) {
	t.Parallel()
	s, err := openStore(filepath.Join(t.TempDir(), "gateway.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.db.Exec(`INSERT INTO repos(id,display_name,created_at,updated_at,merger_session) VALUES('demo','demo',1,1,'s_merger')`); err != nil {
		t.Fatal(err)
	}
	revision := func() string {
		var v string
		if err := s.db.QueryRow(`SELECT COALESCE((SELECT value FROM gateway_state WHERE key='settings_revision'),'')`).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	before := revision()
	if _, err := s.db.Exec(`UPDATE repos SET merger_session='' WHERE id='demo'`); err != nil {
		t.Fatalf("removing the merger: %v", err)
	}
	if after := revision(); after == before || after != "1" {
		t.Fatalf("settings_revision = %q after the merger left (was %q), want 1", after, before)
	}
}

// The upgrade vacuums the file once, so the pages of the dropped tables go
// back to the disk, and a file that is already at 280 is not vacuumed again.
func TestMigration280VacuumsOnce(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "gateway.db")
	old, err := openStoreWith(path, storeOpen{migrations: before280()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<400)
		INSERT INTO standing_orders(id,text,saved_at,kind) SELECT 'o'||i, hex(randomblob(2000)), i, 'fact' FROM n`); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	size := func() int64 { return fileSize(path) }
	grown := size()

	var lines []string
	s, err := openStoreWith(path, storeOpen{logf: func(event string, kv ...any) { lines = append(lines, event) }})
	if err != nil {
		t.Fatal(err)
	}
	var free int
	if err := s.db.QueryRow(`PRAGMA freelist_count`).Scan(&free); err != nil || free != 0 {
		t.Fatalf("free pages after the upgrade = %d, %v; want 0", free, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if shrunk := size(); shrunk >= grown/2 {
		t.Fatalf("file is %d bytes after the upgrade, was %d: the vacuum gave nothing back", shrunk, grown)
	}
	if got := strings.Join(lines, ","); got != "db.vacuum" {
		t.Fatalf("log lines of the upgrade = %q, want one db.vacuum", got)
	}

	lines = nil
	s, err = openStoreWith(path, storeOpen{logf: func(event string, kv ...any) { lines = append(lines, event) }})
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if len(lines) != 0 {
		t.Fatalf("a second open logged %v, want no vacuum", lines)
	}
}
