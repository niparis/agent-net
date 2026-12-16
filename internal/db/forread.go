package db

import (
	"context"
	"database/sql"
	"errors"

	"github.com/niparis/agent-net/internal/sqlitecache"
)

// Conn is what a store runs its statements on: a *DB or a *sql.DB.
type Conn interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	PrepareContext(ctx context.Context, query string) (*sql.Stmt, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
	Begin() (*sql.Tx, error)
}

// ForRead returns c as one cached read sees it: every statement run through it
// is recorded by the read recorder of ctx (see sqlitecache.ReadRecorder),
// whichever context or method it runs with. A load uses it for all it reads, so
// the helpers it calls need no context of their own. Without a recorder in ctx
// it is c itself.
func ForRead(ctx context.Context, c Conn) Conn {
	if sqlitecache.ReadRecorderFrom(ctx) == nil {
		return c
	}
	// A view of a view is a view of its handle, for the inner read.
	if outer, ok := c.(forRead); ok {
		c = outer.c
	}
	return forRead{ctx, c}
}

type forRead struct {
	ctx context.Context
	c   Conn
}

// with is ctx carrying the view's recorder, unless it has one.
func (r forRead) with(ctx context.Context) context.Context {
	if sqlitecache.ReadRecorderFrom(ctx) != nil {
		return ctx
	}
	return sqlitecache.WithReadRecorder(ctx, sqlitecache.ReadRecorderFrom(r.ctx))
}

func (r forRead) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return r.c.ExecContext(r.with(ctx), query, args...)
}

func (r forRead) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return r.c.QueryContext(r.with(ctx), query, args...)
}

func (r forRead) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return r.c.QueryRowContext(r.with(ctx), query, args...)
}

// PrepareContext refuses: a kept statement runs later with a context this view
// does not see, and its reads would be lost.
func (r forRead) PrepareContext(context.Context, string) (*sql.Stmt, error) {
	return nil, errors.New("a recorded read does not prepare statements")
}

func (r forRead) Exec(query string, args ...any) (sql.Result, error) {
	return r.c.ExecContext(r.ctx, query, args...)
}

func (r forRead) Query(query string, args ...any) (*sql.Rows, error) {
	return r.c.QueryContext(r.ctx, query, args...)
}

func (r forRead) QueryRow(query string, args ...any) *sql.Row {
	return r.c.QueryRowContext(r.ctx, query, args...)
}

// Begin starts a transaction whose statements are recorded too.
func (r forRead) Begin() (*sql.Tx, error) {
	if b, ok := r.c.(interface {
		BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
	}); ok {
		return b.BeginTx(r.ctx, nil)
	}
	return nil, errors.New("this handle cannot start a recorded transaction")
}
