// Package claude is a fixture for a package under internal/daemon. The daemon
// keeps its own SQL, so the raw SQL check does not apply to it.
package claude

import "database/sql"

func count(d *sql.DB) (int, error) {
	var n int
	err := d.QueryRow("SELECT COUNT(*) FROM sessions").Scan(&n)
	return n, err
}
