package db

import (
	"path/filepath"
	"testing"
)

func TestVacuumIntoWritesASnapshotThatPassesTheIntegrityCheck(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "gateway.db")
	d := openTestDB(t, src)
	if _, err := d.Exec(`CREATE TABLE kept (v TEXT); INSERT INTO kept VALUES ('row')`); err != nil {
		t.Fatal(err)
	}

	dst := filepath.Join(dir, "snapshot.db")
	if err := VacuumInto(src, dst); err != nil {
		t.Fatal(err)
	}

	snapshot, err := OpenSnapshot(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	if err := snapshot.IntegrityCheck(); err != nil {
		t.Fatal(err)
	}
	if got := strings1(t, snapshot, `SELECT v FROM kept`); len(got) != 1 || got[0] != "row" {
		t.Fatalf("snapshot rows = %q", got)
	}
}
