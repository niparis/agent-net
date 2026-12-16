package db

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/db/dbtest"
)

// openTestDB opens a store file and leaves the migration to the test.
func openTestDB(t *testing.T, path string) *DB {
	t.Helper()
	d, err := Open(path, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func migratedDB(t *testing.T, path string, steps []string) *DB {
	t.Helper()
	d := openTestDB(t, path)
	if err := d.Migrate(steps); err != nil {
		t.Fatal(err)
	}
	return d
}

func wantVersion(t *testing.T, d *DB, want, steps int) {
	t.Helper()
	var rows, top int
	if err := d.QueryRow(`SELECT COUNT(*), MAX(version) FROM schema_version`).Scan(&rows, &top); err != nil || rows != steps || top != want {
		t.Fatalf("schema_version = %d rows up to %d, %v; want %d up to %d", rows, top, err, steps, want)
	}
}

// strings1 returns the one text column of each row of query.
func strings1(t *testing.T, d *DB, query string) []string {
	t.Helper()
	rows, err := d.Query(query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// dataListing prints every row of every table but schema_version, one line per
// row. The seed writes one time stamp in several rows; it prints as NOW.
func dataListing(t *testing.T, d *DB, stamp int64) string {
	t.Helper()
	var b strings.Builder
	for _, table := range strings1(t, d, `SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' AND name<>'schema_version' ORDER BY name`) {
		var parts []string
		for _, col := range strings1(t, d, fmt.Sprintf(`SELECT name FROM pragma_table_info('%s') ORDER BY cid`, table)) {
			parts = append(parts, fmt.Sprintf(`'%s=' || quote("%s")`, col, col))
		}
		lines := strings1(t, d, fmt.Sprintf(`SELECT %s FROM "%s"`, strings.Join(parts, " || ' ' || "), table))
		slices.Sort(lines)
		for _, l := range lines {
			fmt.Fprintf(&b, "%s %s\n", table, strings.ReplaceAll(l, "="+strconv.FormatInt(stamp, 10), "=NOW"))
		}
	}
	return b.String()
}

func wantFile(t *testing.T, name, got string) {
	t.Helper()
	want, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("differs from %s:\n%s", name, dbtest.FirstDiff(got, string(want)))
	}
}

// testdata/schema_v280.golden is the listing of a new database made by the 280
// historical migrations of v0.6.81 (commit 91d3250539), and
// testdata/seed_v280.golden holds the rows they seeded. A new database made
// from schema.sql and seed.sql must match both, entry by entry. Every step
// after the baseline then applies.
func TestFreshDatabaseIsTheV280SchemaAndSeedThenEveryStep(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "gateway.db")
	// The seed stamps whole milliseconds.
	before := time.Now().Add(-time.Second).UnixNano()
	d := migratedDB(t, path, []string{})
	wantVersion(t, d, BaselineVersion, 1)
	wantFile(t, "schema_v280.golden", dbtest.SchemaListing(t, d.Writer()))
	var stamp int64
	if err := d.QueryRow(`SELECT set_at FROM node_scopes WHERE node='cto' AND kind='admin'`).Scan(&stamp); err != nil {
		t.Fatal(err)
	}
	if stamp < before || stamp > time.Now().UnixNano() {
		t.Fatalf("seed stamp %d is not the time of the open", stamp)
	}
	wantFile(t, "seed_v280.golden", dataListing(t, d, stamp))

	if err := d.Migrate(Migrations()); err != nil {
		t.Fatal(err)
	}
	wantVersion(t, d, BaselineVersion+len(Migrations()), 1+len(Migrations()))
	if got := strings1(t, d, `SELECT name FROM pragma_table_info('friction') WHERE name='digest_id'`); len(got) != 0 {
		t.Fatal("step 281 did not run: friction still has digest_id")
	}
}

// A file at 280, as every v0.6.81 gateway left it, has steps pending and takes
// them once.
func TestFileAt280UpgradesOnce(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "gateway.db")
	old := migratedDB(t, path, []string{})
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	d := openTestDB(t, path)
	if pending, err := d.UpgradePending(Migrations()); err != nil || !pending {
		t.Fatalf("UpgradePending = %v, %v; want true for a 280 file", pending, err)
	}
	if err := d.Migrate(Migrations()); err != nil {
		t.Fatal(err)
	}
	if pending, err := d.UpgradePending(Migrations()); err != nil || pending {
		t.Fatalf("UpgradePending = %v, %v; want false after the upgrade", pending, err)
	}
	wantVersion(t, d, BaselineVersion+len(Migrations()), 1+len(Migrations()))
}

// The steps before the baseline are gone. A file from before v0.6.81 is
// refused untouched, and the error names the release that can upgrade it.
func TestFileOlderThanTheBaselineIsRefused(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "gateway.db")
	d := openTestDB(t, path)
	if _, err := d.Exec(`CREATE TABLE schema_version (version INTEGER NOT NULL); INSERT INTO schema_version (version) VALUES (279)`); err != nil {
		t.Fatal(err)
	}
	if pending, err := d.UpgradePending(Migrations()); err != nil || pending {
		t.Fatalf("UpgradePending = %v, %v; want false: a refused file needs no backup", pending, err)
	}
	err := d.Migrate(Migrations())
	if err == nil || !strings.Contains(err.Error(), "schema version 279 is older") || !strings.Contains(err.Error(), "install agent-net v0.6.81") {
		t.Fatalf("error %v does not name the version and v0.6.81", err)
	}
	if got := strings1(t, d, `SELECT name FROM sqlite_master WHERE type='table'`); !slices.Equal(got, []string{"schema_version"}) {
		t.Fatalf("the refused file has tables %v; want only schema_version", got)
	}
}

// schema.sql and seed.sql are the squashed history. Editing either would give
// new files a store that no upgraded file has. testdata/schema.lock holds their
// hashes.
func TestBaselineSchemaIsLocked(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("testdata/schema.lock")
	if err != nil {
		t.Fatal(err)
	}
	var got strings.Builder
	for _, f := range []struct{ name, text string }{{"schema.sql", baselineSchema}, {"seed.sql", baselineSeed}} {
		sum := sha256.Sum256([]byte(f.text))
		fmt.Fprintf(&got, "%s  %s\n", hex.EncodeToString(sum[:]), f.name)
	}
	if got.String() != string(raw) {
		t.Fatalf("the baseline changed; it never changes: add a new file in migrations/ instead.\ngot:\n%swant:\n%s", got.String(), raw)
	}
}

// Step N of the list is migrations/N_name.sql, numbered without a gap, so the
// file name says which version it makes.
func TestMigrationFilesAreNumberedFromTheBaseline(t *testing.T) {
	t.Parallel()
	entries, err := os.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(Migrations()) {
		t.Fatalf("migrations/ holds %d entries, %d are embedded; every entry is a .sql step", len(entries), len(Migrations()))
	}
	for i, e := range entries {
		if prefix := fmt.Sprintf("%04d_", BaselineVersion+1+i); !strings.HasPrefix(e.Name(), prefix) {
			t.Errorf("migrations/%s does not start with %s", e.Name(), prefix)
		}
	}
}
