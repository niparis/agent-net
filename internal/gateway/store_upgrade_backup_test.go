package gateway

import (
	"bytes"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	storedb "github.com/niparis/agent-net/internal/db"
)

// snapshotSchemaVersion reads the version of a database file without opening it
// through the store, which would migrate it.
func snapshotSchemaVersion(t *testing.T, path string) int {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version int
	if err := db.QueryRow(`SELECT COALESCE(MAX(version),0) FROM schema_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	return version
}

// seedGatewayParts adds the CA and the server key to a
// data directory, as the first gateway start does. A test that rewinds a store
// and opens it through the gateway needs them for the automatic upgrade backup.
func seedGatewayParts(t *testing.T, dir string, s *Store) {
	t.Helper()
	if _, err := loadOrCreateCA(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := loadOrCreateServerKey(dir); err != nil {
		t.Fatal(err)
	}
}

// newGatewayDataDir starts a gateway once so the folder holds a database, a
// CA like a real machine.
func newGatewayDataDir(t *testing.T, root string) string {
	t.Helper()
	dataDir := filepath.Join(root, "gateway")
	g, err := New(Options{DataDir: dataDir, Version: "v0.5.61"})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	return dataDir
}

func TestGatewayOpenWithoutPendingMigrationsWritesNoBackup(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dataDir := newGatewayDataDir(t, root)
	g, err := New(Options{DataDir: dataDir, Version: "v0.5.61"})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	if entries, err := os.ReadDir(filepath.Join(root, "gateway-backups")); err == nil {
		t.Fatalf("a store with no pending migrations wrote a backup: %v", entries)
	}
}

// syntheticStep stands in for migration 281, the first step after the
// version 280 baseline. No release has one yet.
var syntheticStep = []string{`CREATE TABLE synthetic_step (id INTEGER PRIMARY KEY);`}

// baselineDataDir makes a gateway data folder whose store is at the baseline,
// with the CA and server key a real machine has, and returns the store path.
func baselineDataDir(t *testing.T, root string) string {
	t.Helper()
	dataDir := filepath.Join(root, "gateway")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dataDir, "gateway.db")
	s, err := openStoreWith(path, storeOpen{migrations: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	seedGatewayParts(t, dataDir, s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// openWithStep opens the store at path the way the gateway does, with the
// synthetic step pending, and returns its log lines.
func openWithStep(path string) (*Store, string, error) {
	var logs bytes.Buffer
	logf := func(event string, kv ...any) {
		fmt.Fprint(&logs, "event=", event)
		for i := 0; i+1 < len(kv); i += 2 {
			fmt.Fprintf(&logs, " %v=%v", kv[i], kv[i+1])
		}
		logs.WriteString("\n")
	}
	s, err := openStoreWith(path, storeOpen{seed: freshDatabaseSeed, upgradeBackup: true, version: "v0.6.1", logf: logf, migrations: syntheticStep})
	return s, logs.String(), err
}

func TestStoreUpgradeBackupBeforeAStepAfterTheBaseline(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := baselineDataDir(t, root)
	s, logs, err := openWithStep(path)
	if err != nil {
		t.Fatalf("store did not open: %v", err)
	}
	defer s.Close()
	backupsDir := filepath.Join(root, "gateway-backups")
	entries, err := os.ReadDir(backupsDir)
	if err != nil {
		t.Fatalf("upgrade wrote no backup: %v", err)
	}
	if len(entries) != 1 || !entries[0].IsDir() || !strings.HasPrefix(entries[0].Name(), "pre-v0.6.1-") {
		t.Fatalf("backup folder: %v, want one pre-v0.6.1- folder", entries)
	}
	dir := filepath.Join(backupsDir, entries[0].Name())
	for _, file := range []string{"gateway.db", "ca.pem", "ca.key", "server-key.pem"} {
		if _, err := os.Stat(filepath.Join(dir, file)); err != nil {
			t.Errorf("backup is missing %s: %v", file, err)
		}
	}
	if got := snapshotSchemaVersion(t, filepath.Join(dir, "gateway.db")); got != baselineSchemaVersion {
		t.Fatalf("backup schema = %d, want the old %d: the snapshot was taken after the step", got, baselineSchemaVersion)
	}
	if got, err := s.SchemaVersion(); err != nil || got != baselineSchemaVersion+1 {
		t.Fatalf("live schema = %d, %v; want %d", got, err, baselineSchemaVersion+1)
	}
	if !tableExistsIn(t, s.db.Writer(), "synthetic_step") {
		t.Fatal("the step after the baseline did not run")
	}
	if !strings.Contains(logs, "event=gateway.backup.before_upgrade") || !strings.Contains(logs, dir) || !strings.Contains(logs, "size=") {
		t.Fatalf("log line does not name the folder and its size: %q", logs)
	}
}

func TestStoreUpgradeBackupFailureRunsNoStep(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := baselineDataDir(t, root)
	// A regular file where the backup folder belongs makes writing it fail.
	if err := os.WriteFile(filepath.Join(root, "gateway-backups"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, logs, err := openWithStep(path)
	if err == nil {
		s.Close()
		t.Fatal("the store ran a step without a backup")
	}
	if !strings.Contains(logs, "event=gateway.backup.before_upgrade_failed") || !strings.Contains(logs, "err=") {
		t.Fatalf("log line does not name the failure: %q", logs)
	}
	if got := snapshotSchemaVersion(t, path); got != baselineSchemaVersion {
		t.Fatalf("schema = %d, want the old %d: a step ran without a backup", got, baselineSchemaVersion)
	}
}

// A 280 file takes the shipped steps once, after a backup of the 280 file.
func TestStoreAt280TakesTheShippedStepsAfterABackup(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := baselineDataDir(t, root)
	s, err := openStoreWith(path, storeOpen{upgradeBackup: true, version: "v0.6.81"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	entries, err := os.ReadDir(filepath.Join(root, "gateway-backups"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("backup folders: %v, %v; want one", entries, err)
	}
	if got := snapshotSchemaVersion(t, filepath.Join(root, "gateway-backups", entries[0].Name(), "gateway.db")); got != baselineSchemaVersion {
		t.Fatalf("backup schema = %d, want the old %d", got, baselineSchemaVersion)
	}
	if got, err := s.SchemaVersion(); err != nil || got != baselineSchemaVersion+len(migrations) {
		t.Fatalf("live schema = %d, %v; want %d", got, err, baselineSchemaVersion+len(migrations))
	}
}

// tableExistsIn reports whether db has a table of that name.
func tableExistsIn(t *testing.T, db *sql.DB, name string) bool {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n > 0
}

func TestUpgradeBackupCopiesCheckpointedWALWithoutRebuilding(t *testing.T) {
	root := t.TempDir()
	path := baselineDataDir(t, root)
	// The engine's writer, as at start-up: WAL, and no checkpoint of its own.
	db, err := storedb.Open(path, storedb.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE backup_payload (value BLOB); INSERT INTO backup_payload VALUES (randomblob(200000)); DELETE FROM backup_payload; INSERT INTO backup_payload VALUES ('kept in WAL')`); err != nil {
		t.Fatal(err)
	}
	var free int
	if err := db.QueryRow(`PRAGMA freelist_count`).Scan(&free); err != nil || free == 0 {
		t.Fatalf("fixture freelist = %d, %v", free, err)
	}
	s := &Store{db: db, path: path}
	dest, err := s.backupBeforeUpgrade("test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := sql.Open("sqlite", "file:"+filepath.Join(dest, "gateway.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	var got string
	if err := snapshot.QueryRow(`SELECT value FROM backup_payload`).Scan(&got); err != nil || got != "kept in WAL" {
		t.Fatalf("snapshot WAL data = %q, %v", got, err)
	}
	var snapshotFree int
	if err := snapshot.QueryRow(`PRAGMA freelist_count`).Scan(&snapshotFree); err != nil || snapshotFree != free {
		t.Fatalf("snapshot freelist = %d, %v; want %d", snapshotFree, err, free)
	}
}

func TestUpgradeBackupStopsWhenCheckpointIsBusy(t *testing.T) {
	root := t.TempDir()
	path := baselineDataDir(t, root)
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=wal_autocheckpoint(0)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE backup_busy (value INTEGER); INSERT INTO backup_busy VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	reader, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Rollback()
	var value int
	if err := reader.QueryRow(`SELECT value FROM backup_busy`).Scan(&value); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE backup_busy SET value=2`); err != nil {
		t.Fatal(err)
	}
	// The engine's writer takes the checkpoint. It answers busy at once here,
	// where start-up would wait for the file.
	writer, err := storedb.Open(path, storedb.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if _, err := writer.Exec(`PRAGMA busy_timeout=0`); err != nil {
		t.Fatal(err)
	}
	s := &Store{db: writer, path: path}
	dest, err := s.backupBeforeUpgrade("test", time.Now())
	if err == nil {
		t.Fatal("backup succeeded with a busy checkpoint")
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatalf("partial backup remains: %v", err)
	}
}
