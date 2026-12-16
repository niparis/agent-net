// Package db is a fixture standing in for the repository's internal/db. The
// gateway fixture imports it to get a *DB whose methods return database/sql
// types.
package db

import "database/sql"

type DB struct{}

func (*DB) Query(string, ...any) (*sql.Rows, error) { return nil, nil }

func (*DB) QueryRow(string, ...any) *sql.Row { return nil }
