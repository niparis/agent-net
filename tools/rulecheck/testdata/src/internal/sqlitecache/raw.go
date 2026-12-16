// Package sqlitecache is a fixture for the SQLite cache. It opens its own
// database, so the raw SQL check does not apply to it.
package sqlitecache

import "database/sql"

func open(path string) (*sql.DB, error) {
	return sql.Open("sqlite", path)
}
