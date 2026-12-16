package nodes

import (
	"database/sql"

	"github.com/niparis/agent-net/internal/db"
)

// Querier is a store or a transaction that reads several rows.
type Querier interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

// RowQuerier is a store or a transaction that answers one row.
type RowQuerier interface {
	QueryRow(query string, args ...any) *sql.Row
}

// On returns the statements of queries.sql over h: a *db.DB, a *sql.Tx, or one
// of the narrower handles the gateway passes around. See db.On.
func On(h any) *Queries { return New(db.On(h)) }
