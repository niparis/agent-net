package db

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// Handle is the context-first handle that sqlc's generated code takes. Each
// generated package declares its own DBTX interface. Handle has the methods of
// all of them, so it satisfies each one by its shape.
type Handle struct{ h any }

// On returns the statements of a domain's queries.sql over h: a *DB, a *sql.Tx,
// or one of the narrower handles the gateway passes around. Each statement runs
// through h's plain method (Exec, Query or QueryRow), so a wrapper that
// overrides one of those still sees it. The statement arrives without sqlc's
// "-- name:" line: tests and statement observers tell statements apart by
// their first word.
func On(h any) Handle { return Handle{h} }

func (a Handle) ExecContext(_ context.Context, query string, args ...any) (sql.Result, error) {
	return a.h.(interface {
		Exec(string, ...any) (sql.Result, error)
	}).Exec(statement(query), args...)
}

func (a Handle) QueryContext(_ context.Context, query string, args ...any) (*sql.Rows, error) {
	return a.h.(interface {
		Query(string, ...any) (*sql.Rows, error)
	}).Query(statement(query), args...)
}

func (a Handle) QueryRowContext(_ context.Context, query string, args ...any) *sql.Row {
	return a.h.(interface {
		QueryRow(string, ...any) *sql.Row
	}).QueryRow(statement(query), args...)
}

// PrepareContext is part of the generated handle interface. No statement of a
// domain's queries.sql prepares, so it never runs.
func (a Handle) PrepareContext(context.Context, string) (*sql.Stmt, error) {
	return nil, errors.New("the statements of queries.sql do not prepare")
}

// statement returns query without sqlc's leading "-- name:" line, trimmed of
// the whitespace around it.
func statement(query string) string {
	if strings.HasPrefix(query, "-- name: ") {
		_, query, _ = strings.Cut(query, "\n")
	}
	return strings.TrimSpace(query)
}
