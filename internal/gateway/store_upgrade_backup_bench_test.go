package gateway

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// BenchmarkUpgradeBackup uses generated data so it never reads a live store.
func BenchmarkUpgradeBackup(b *testing.B) {
	root := b.TempDir()
	data := filepath.Join(root, "gateway")
	if err := os.Mkdir(data, 0700); err != nil {
		b.Fatal(err)
	}
	path := filepath.Join(data, "gateway.db")
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(`CREATE TABLE payload (body BLOB); WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<300) INSERT INTO payload SELECT randomblob(1048576) FROM n`); err != nil {
		b.Fatal(err)
	}
	for _, name := range []string{"ca.pem", "ca.key", "server-key.pem"} {
		if err := os.WriteFile(filepath.Join(data, name), []byte("fixture"), 0600); err != nil {
			b.Fatal(err)
		}
	}
	s := &Store{db: &storeDB{w: db}, path: path}
	var busy, frames, folded int
	checkpointStart := time.Now()
	if err := db.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &frames, &folded); err != nil || busy != 0 {
		b.Fatalf("checkpoint: %v busy=%d", err, busy)
	}
	b.Logf("checkpoint: %s", time.Since(checkpointStart))
	copyPath := filepath.Join(root, "copy.db")
	copyStart := time.Now()
	if err := copyPrivateFile(path, copyPath); err != nil {
		b.Fatal(err)
	}
	b.Logf("copy: %s", time.Since(copyStart))
	if err := os.Remove(copyPath); err != nil {
		b.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		b.Fatal(err)
	}
	b.Logf("database bytes: %d", info.Size())
	vacuum := filepath.Join(root, "vacuum.db")
	start := time.Now()
	if _, err := db.Exec(`VACUUM INTO ?`, vacuum); err != nil {
		b.Fatal(err)
	}
	b.Logf("vacuum: %s", time.Since(start))
	start = time.Now()
	snap, err := openSnapshotStore(vacuum)
	if err != nil {
		b.Fatal(err)
	}
	if err := validateBackup(snap); err != nil {
		b.Fatal(err)
	}
	if err := snap.Close(); err != nil {
		b.Fatal(err)
	}
	b.Logf("validation: %s", time.Since(start))
	if err := os.Remove(vacuum); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		dest, err := s.backupBeforeUpgrade("bench", time.Unix(int64(i), 0))
		if err != nil {
			b.Fatal(err)
		}
		b.StopTimer()
		if err := os.RemoveAll(dest); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
	}
}
