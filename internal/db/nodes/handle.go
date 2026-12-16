package nodes

import (
	"context"
	"database/sql"
	"errors"
	"strings"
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
// of the narrower handles the gateway passes around. Each statement runs
// through h's plain method (Exec, Query or QueryRow), so a wrapper that
// overrides one of those still sees it, and runs without sqlc's "-- name:"
// line: tests and statement observers tell statements apart by their first
// word.
func On(h any) *Queries { return New(handle{h}) }

type handle struct{ h any }

func bare(query string) string {
	if strings.HasPrefix(query, "-- name: ") {
		_, query, _ = strings.Cut(query, "\n")
	}
	return strings.TrimSpace(query)
}

func (a handle) ExecContext(_ context.Context, query string, args ...any) (sql.Result, error) {
	return a.h.(interface {
		Exec(string, ...any) (sql.Result, error)
	}).Exec(bare(query), args...)
}

func (a handle) QueryContext(_ context.Context, query string, args ...any) (*sql.Rows, error) {
	return a.h.(Querier).Query(bare(query), args...)
}

func (a handle) QueryRowContext(_ context.Context, query string, args ...any) *sql.Row {
	return a.h.(RowQuerier).QueryRow(bare(query), args...)
}

// PrepareContext is part of the generated handle interface and no nodes
// statement prepares. It never runs.
func (a handle) PrepareContext(context.Context, string) (*sql.Stmt, error) {
	return nil, errors.New("the nodes domain does not prepare statements")
}
