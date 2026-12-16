package db

import "fmt"

const versionQuery = `SELECT COALESCE(MAX(version), 0) FROM schema_version`

// SchemaVersion returns the highest applied migration.
func (d *DB) SchemaVersion() (int, error) {
	var v int
	// The writer answers: the version is what the file says now, and the
	// guard that refuses a newer file runs there too.
	err := d.w.QueryRow(versionQuery).Scan(&v)
	return v, err
}

// UpgradePending says whether an older release made the file and Migrate(steps)
// will change it, so the file needs a backup first. A fresh file has no version
// table and nothing to protect. A file older than the baseline is refused
// before any change, so it needs none either.
func (d *DB) UpgradePending(steps []string) (bool, error) {
	var tables int
	if err := d.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='schema_version'`).Scan(&tables); err != nil {
		return false, err
	}
	if tables == 0 {
		return false, nil
	}
	cur, err := d.SchemaVersion()
	if err != nil {
		return false, err
	}
	return cur >= BaselineVersion && cur < BaselineVersion+len(steps), nil
}

// Migrate brings the file to the version after steps: an empty file gets the
// baseline, then each step after the baseline runs in order. The gateway passes
// Migrations().
func (d *DB) Migrate(steps []string) error {
	if _, err := d.Exec(`CREATE TABLE IF NOT EXISTS schema_version (version INTEGER NOT NULL)`); err != nil {
		return err
	}
	cur, err := d.SchemaVersion()
	if err != nil {
		return err
	}
	latest := BaselineVersion + len(steps)
	// A database from a newer release may hold tables, columns and triggers
	// this binary does not know. Opening it would silently drop the rules the
	// newer code enforced, so refuse and let the owner restore its backup.
	if cur > latest {
		return fmt.Errorf("gateway.db schema version %d is newer than this agent-net (knows %d); upgrade agent-net or restore the backup taken before the upgrade", cur, latest)
	}
	// The steps from an older file to the baseline are no longer in this
	// binary. Nothing is changed, so the owner can upgrade through the last
	// release that has them.
	if cur > 0 && cur < BaselineVersion {
		return fmt.Errorf("gateway.db schema version %d is older than this agent-net can upgrade (needs %d); install agent-net %s, start the gateway once so it upgrades the file, then install this version", cur, BaselineVersion, baselineRelease)
	}
	if cur == 0 {
		if err := d.applyStep(BaselineVersion, baselineSchema, baselineSeed); err != nil {
			return fmt.Errorf("baseline schema: %w", err)
		}
		cur = BaselineVersion
	}
	for v := cur; v < latest; v++ {
		if err := d.applyStep(v+1, steps[v-BaselineVersion]); err != nil {
			return fmt.Errorf("migration %d: %w", v+1, err)
		}
	}
	// applyPending asks for replies from a recipient to a sender. Without this
	// index each request scans every message to that recipient. Created here
	// and not as a versioned migration.
	if _, err := d.Exec(`CREATE INDEX IF NOT EXISTS messages_pair ON messages (sender, recipient, type)`); err != nil {
		return fmt.Errorf("messages pair index: %w", err)
	}
	return nil
}

// applyStep runs stmts and records version in one transaction, so a failed
// step leaves the file at the version before it.
func (d *DB) applyStep(version int, stmts ...string) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO schema_version (version) VALUES (?)`, version); err != nil {
		return err
	}
	return tx.Commit()
}
