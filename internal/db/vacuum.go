package db

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"time"
)

const (
	// vacuumEvery is how often the gateway may run a VACUUM. The hourly
	// maintenance calls MaybeVacuum, but a vacuum rewrites the whole file, so
	// it waits a week between runs.
	vacuumEvery = 7 * 24 * time.Hour
	// vacuumFreePercent is the share of free pages above which a vacuum is
	// worth the rewrite.
	vacuumFreePercent = 20
)

// MaybeVacuum runs VACUUM when more than a fifth of gateway.db is free pages
// and the last vacuum is at least a week old. It returns the file size before
// and after, and whether it ran. It never deletes rows.
func (d *DB) MaybeVacuum(now time.Time) (before, after int64, ran bool, err error) {
	d.vacuumMu.Lock()
	defer d.vacuumMu.Unlock()
	if !d.lastVacuum.IsZero() && now.Sub(d.lastVacuum) < vacuumEvery {
		return 0, 0, false, nil
	}
	var pageCount, freePages int64
	if err = d.QueryRow(`PRAGMA page_count`).Scan(&pageCount); err != nil {
		return 0, 0, false, err
	}
	if err = d.QueryRow(`PRAGMA freelist_count`).Scan(&freePages); err != nil {
		return 0, 0, false, err
	}
	if pageCount <= 0 || freePages*100 <= pageCount*vacuumFreePercent {
		return 0, 0, false, nil
	}
	// Fold the write-ahead log into the database first, so the sizes below
	// describe the file on disk.
	d.Checkpoint()
	before = fileSize(d.path)
	if _, err = d.Exec(`VACUUM`); err != nil {
		return before, before, false, err
	}
	d.Checkpoint()
	after = fileSize(d.path)
	d.lastVacuum = now
	return before, after, true, nil
}

func fileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

// VacuumInto writes a compact, consistent copy of the store file at path to
// dst, which must not exist. It uses a connection of its own, so writes go on
// while it runs.
func VacuumInto(path, dst string) error {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.Exec(`VACUUM INTO ?`, dst)
	return err
}

// IntegrityCheck fails unless SQLite finds the file whole.
func (d *DB) IntegrityCheck() error {
	var result string
	if err := d.QueryRow(`PRAGMA integrity_check`).Scan(&result); err != nil {
		return fmt.Errorf("integrity check: %w", err)
	}
	if result != "ok" {
		return errors.New("integrity check: " + result)
	}
	return nil
}
