package gateway

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// schemaListing prints every entry of sqlite_master, sorted by type and name,
// so two files can be compared without caring in which order SQLite stored
// their entries.
func schemaListing(t *testing.T, db *sql.DB) string {
	t.Helper()
	rows, err := db.Query(`SELECT type, name, tbl_name, COALESCE(sql, '') FROM sqlite_master ORDER BY type, name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var typ, name, tbl, stmt string
		if err := rows.Scan(&typ, &name, &tbl, &stmt); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "%s %s ON %s\n%s\n\n", typ, name, tbl, stmt)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// openRawDB opens a database file without the store, so a test can write a
// schema_version the store would refuse or read a file the store refused.
func openRawDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db
}

// testdata/schema_v280.golden is the listing of a new database made by the 280
// historical migrations of v0.6.81 (commit 91d3250539). A new database made
// from schema.sql must match it entry for entry.
func TestBaselineSchemaMatchesTheMigratedV280Schema(t *testing.T) {
	t.Parallel()
	s, err := openStoreWith(filepath.Join(t.TempDir(), "gateway.db"), storeOpen{migrations: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	want, err := os.ReadFile("testdata/schema_v280.golden")
	if err != nil {
		t.Fatal(err)
	}
	if got := schemaListing(t, s.db.w); got != string(want) {
		t.Fatalf("the baseline schema differs from the migrated v280 schema:\n%s", firstDiff(got, string(want)))
	}
	if v, err := s.SchemaVersion(); err != nil || v != baselineSchemaVersion {
		t.Fatalf("schema version = %d, %v; want %d", v, err, baselineSchemaVersion)
	}
	var steps int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM schema_version`).Scan(&steps); err != nil || steps != 1 {
		t.Fatalf("schema_version rows = %d, %v; want the one baseline row", steps, err)
	}
}

// firstDiff shows the first line where got and want differ.
func firstDiff(got, want string) string {
	g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
	for i := 0; i < len(g) || i < len(w); i++ {
		var gl, wl string
		if i < len(g) {
			gl = g[i]
		}
		if i < len(w) {
			wl = w[i]
		}
		if gl != wl {
			return fmt.Sprintf("line %d\n got: %s\nwant: %s", i+1, gl, wl)
		}
	}
	return "no line differs"
}

// The baseline seeds the rows the historical migrations seeded: the CTO agent
// with its default charter and scopes, and the gateway_state markers.
func TestBaselineSeedsTheCTOAndTheStateMarkers(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s, err := openStore(filepath.Join(dir, "gateway.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	wantCTODefaults(t, ctoCharter(t, s), "")
	scopes, err := s.NodeScopes("cto")
	if err != nil || len(scopes) != 2 {
		t.Fatalf("cto scopes = %+v, %v; want admin and permissions over all", scopes, err)
	}
	state := map[string]string{}
	rows, err := s.db.Query(`SELECT key, value FROM gateway_state`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			t.Fatal(err)
		}
		state[k] = v
	}
	rows.Close()
	want := map[string]string{
		"graph_cutover_version": "", "graph_cutover_upgraded_at": "0", "graph_ref_gate": "0",
		"cto_default_charter_v1": "accepts,refuses,escalate,rules", "cto_legacy_route_start": "",
		"front_door_flush_v1": "0", "node_scopes_seeded": "1", "org_tree_built": "1", "worker_runs_version": "0",
		"settings_revision": "0",
	}
	if len(state) != len(want) {
		t.Errorf("gateway_state holds %d keys, want the %d seeded ones: %v", len(state), len(want), state)
	}
	for k, v := range want {
		if got, ok := state[k]; !ok || got != v {
			t.Errorf("gateway_state %s = %q (present %t), want %q", k, got, ok, v)
		}
	}
	// Migration 280 deletes the token of the dropped settings_token columns.
	if _, ok := state["settings_network_token"]; ok {
		t.Errorf("gateway_state still holds settings_network_token")
	}
	var agents int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM agents`).Scan(&agents); err != nil || agents != 1 {
		t.Fatalf("agents rows = %d, %v; want only the CTO", agents, err)
	}
}

// schema.sql is the squashed history. Editing it would give new files a
// schema that no upgraded file has. testdata/schema.lock holds its hash.
func TestBaselineSchemaIsLocked(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("testdata/schema.lock")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(baselineSchema))
	if got := hex.EncodeToString(sum[:]); got != strings.TrimSpace(string(raw)) {
		t.Fatalf("schema.sql changed (sha256 %s); the baseline never changes: add a new migration at the end of migrations instead", got)
	}
}

// A file already at version 280, as every v0.6.81 gateway left it, takes the
// steps after the baseline once and keeps its rows.
func TestStoreAtBaselineOpensUnchanged(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "gateway.db")
	s, err := openStoreWith(path, storeOpen{migrations: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	node, _, err := s.CreateNode("kept", "linux")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenStore(path)
	if err != nil {
		t.Fatalf("upgrade from the baseline: %v", err)
	}
	before := schemaListing(t, s.db.w)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = OpenStore(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s.Close()
	if got := schemaListing(t, s.db.w); got != before {
		t.Fatalf("reopen changed the schema:\n%s", firstDiff(got, before))
	}
	var hostname string
	if err := s.db.QueryRow(`SELECT hostname FROM nodes WHERE id=?`, node).Scan(&hostname); err != nil || hostname != "kept" {
		t.Fatalf("node after reopen = %q, %v", hostname, err)
	}
	var steps, top int
	latest := baselineSchemaVersion + len(migrations)
	if err := s.db.QueryRow(`SELECT COUNT(*), MAX(version) FROM schema_version`).Scan(&steps, &top); err != nil || steps != 1+len(migrations) || top != latest {
		t.Fatalf("schema_version = %d rows up to %d, %v; want each step once up to %d", steps, top, err, latest)
	}
}

// An empty file gets the v280 baseline, recorded as its one schema_version row.
func TestEmptyFileGetsTheV280Baseline(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "gateway.db")
	s, err := openStoreWith(path, storeOpen{migrations: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if v, err := s.SchemaVersion(); err != nil || v != 280 {
		t.Fatalf("schema version = %d, %v; want 280", v, err)
	}
	var steps int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM schema_version`).Scan(&steps); err != nil || steps != 1 {
		t.Fatalf("schema_version rows = %d, %v; want the one baseline row", steps, err)
	}
}

// A file at version 280, as every v0.6.81 gateway left it, opens as itself:
// the baseline is the newest version, so it needs no step and no backup.
func TestStoreAtV280OpensAsItselfWithoutABackup(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := baselineDataDir(t, root)
	s, err := openStoreWith(path, storeOpen{upgradeBackup: true, version: "v0.6.81", migrations: []string{}})
	if err != nil {
		t.Fatalf("a file at 280 did not open: %v", err)
	}
	defer s.Close()
	if v, err := s.SchemaVersion(); err != nil || v != 280 {
		t.Fatalf("schema version = %d, %v; want 280 unchanged", v, err)
	}
	if _, err := os.Stat(filepath.Join(root, "gateway-backups")); err == nil {
		t.Fatal("a file already at the baseline got an upgrade backup")
	}
	want := baselineListing(t)
	if got := schemaListing(t, s.db.w); got != want {
		t.Fatalf("opening a 280 file changed its schema:\n%s", firstDiff(got, want))
	}
}

// baselineListing is the schema listing a store at the current baseline has.
func baselineListing(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gateway.db")
	s, err := openStoreWith(path, storeOpen{migrations: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	return schemaListing(t, s.db.w)
}

// writeSchemaVersion makes a file that claims version v and holds nothing else.
func writeSchemaVersion(t *testing.T, path string, v int) {
	t.Helper()
	db := openRawDB(t, path)
	if _, err := db.Exec(`CREATE TABLE schema_version (version INTEGER NOT NULL); INSERT INTO schema_version (version) VALUES (?)`, v); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

// The steps before the baseline are gone. A file from before v0.6.81 is
// refused untouched, and the error names the release that can upgrade it.
func TestStoreOlderThanBaselineIsRefused(t *testing.T) {
	t.Parallel()
	for _, v := range []int{1, 261, 279} {
		path := filepath.Join(t.TempDir(), "gateway.db")
		writeSchemaVersion(t, path, v)
		s, err := openStore(path, nil)
		if err == nil {
			s.Close()
			t.Fatalf("version %d opened; want it refused", v)
		}
		if !strings.Contains(err.Error(), fmt.Sprintf("schema version %d is older", v)) || !strings.Contains(err.Error(), "install agent-net v0.6.81") {
			t.Fatalf("version %d: error %q does not name the version and v0.6.81", v, err)
		}
		var tables, top int
		db := openRawDB(t, path)
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table'`).Scan(&tables); err != nil || tables != 1 {
			t.Fatalf("version %d: refused file has %d tables, %v; want only schema_version", v, tables, err)
		}
		if err := db.QueryRow(`SELECT MAX(version) FROM schema_version`).Scan(&top); err != nil || top != v {
			t.Fatalf("version %d: refused file is now at %d, %v", v, top, err)
		}
	}
}

func TestStoreNewerThanTheLastMigrationIsRefused(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "gateway.db")
	writeSchemaVersion(t, path, baselineSchemaVersion+len(migrations)+1)
	s, err := openStore(path, nil)
	if err == nil {
		s.Close()
		t.Fatal("a newer file opened; want it refused")
	}
	if !strings.Contains(err.Error(), "is newer than this agent-net") {
		t.Fatalf("error %q does not say the file is newer", err)
	}
}
