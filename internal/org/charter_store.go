package org

import (
	"context"
	"database/sql"

	dborg "github.com/niparis/agent-net/internal/db/org"
)

// The three old charter stores had the same shape. Repo values use level
// "repo" and the repo name as scope; agent values use level "agent" and the
// agent id. Every charter read and write goes through these four helpers.

// charterValueTx returns the stored value, or sql.ErrNoRows.
func charterValueTx(q dborg.DBTX, level, scope, attr string) (string, error) {
	return dborg.New(q).CharterValue(context.Background(), dborg.CharterValueParams{Level: level, Scope: scope, Attr: attr})
}

// putCharterValueTx writes the value, or deletes the row when value is empty.
func putCharterValueTx(tx *sql.Tx, level, scope, attr, value, actor string, now int64) error {
	q := dborg.New(tx)
	if value == "" {
		return q.DeleteCharterValue(context.Background(), dborg.DeleteCharterValueParams{Level: level, Scope: scope, Attr: attr})
	}
	return q.PutCharterValue(context.Background(), dborg.PutCharterValueParams{
		Level: level, Scope: scope, Attr: attr, Value: value,
		UpdatedAt: now, UpdatedBy: actor,
	})
}

// clearLegacyCharterValuesTx removes legacy accepts/refuses/rules rows for one
// scope when its flat purpose is written or cleared.
func clearLegacyCharterValuesTx(tx *sql.Tx, level, scope string) error {
	return dborg.New(tx).DeleteLegacyCharterValues(context.Background(), dborg.DeleteLegacyCharterValuesParams{Level: level, Scope: scope})
}
