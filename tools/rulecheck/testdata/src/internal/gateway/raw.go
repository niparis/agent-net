// Package gateway is a fixture for the raw SQL check. Its import path ends in
// internal/gateway, so the check applies to it.
package gateway

import (
	"context"
	"database/sql"
	"net/url"
	"syscall"

	"internal/db"
)

// queryer is a narrow handle, the shape a gateway helper takes.
type queryer interface {
	Query(string, ...any) (*sql.Rows, error)
}

func openDirect() {
	d, _ := sql.Open("sqlite", "state.db") // want `opens a database`
	_ = d
}

func openPool() {
	d := sql.OpenDB(nil) // want `opens a database`
	_ = d
}

func onPool(d *sql.DB) {
	rows, _ := d.Query("SELECT id FROM nodes") // want `runs raw SQL`
	_ = rows
}

func onTx(tx *sql.Tx) {
	_, _ = tx.ExecContext(context.Background(), "DELETE FROM nodes") // want `runs raw SQL`
}

func onStore(store *db.DB) {
	row := store.QueryRow("SELECT name FROM nodes") // want `runs raw SQL`
	_ = row
}

func onInterface(q queryer) {
	rows, _ := q.Query("SELECT id FROM nodes") // want `runs raw SQL`
	_ = rows
}

func onPrepared(d *sql.DB) {
	stmt, _ := d.Prepare("SELECT 1") // want `runs raw SQL`
	_ = stmt
}

// The next calls share a name with a statement method, but return no database
// type. They are not raw SQL.
func notSQL() {
	u, _ := url.Parse("https://example.test/?a=1")
	_ = u.Query()
	_ = syscall.Exec("/bin/true", nil, nil)
}
