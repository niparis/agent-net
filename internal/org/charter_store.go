package org

import "database/sql"

// rowQuerier is a store or a transaction.
type rowQuerier interface {
	QueryRow(string, ...any) *sql.Row
}

// The three old charter stores had the same shape. Repo values use level
// "repo" and the repo name as scope; agent values use level "agent" and the
// agent id. Every charter read and write goes through these four helpers.

// charterValueTx returns the stored value, or sql.ErrNoRows.
func charterValueTx(q rowQuerier, level, scope, attr string) (string, error) {
	var value string
	err := q.QueryRow(`SELECT value FROM charter_values WHERE level=? AND scope=? AND attr=?`, level, scope, attr).Scan(&value)
	return value, err
}

// putCharterValueTx writes the value, or deletes the row when value is empty.
func putCharterValueTx(tx *sql.Tx, level, scope, attr, value, actor string, now int64) error {
	if value == "" {
		_, err := tx.Exec(`DELETE FROM charter_values WHERE level=? AND scope=? AND attr=?`, level, scope, attr)
		return err
	}
	_, err := tx.Exec(`INSERT INTO charter_values VALUES(?,?,?,?,?,?) ON CONFLICT(level,scope,attr) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at,updated_by=excluded.updated_by`, level, scope, attr, value, now, actor)
	return err
}

// clearLegacyCharterValuesTx removes legacy accepts/refuses/rules rows for one
// scope when its flat purpose is written or cleared.
func clearLegacyCharterValuesTx(tx *sql.Tx, level, scope string) error {
	_, err := tx.Exec(`DELETE FROM charter_values WHERE level=? AND scope=? AND attr IN ('accepts','refuses','rules')`, level, scope)
	return err
}
