// Package friction holds the fixed-shape SQL of the friction table, and the Go
// code that sqlc writes from it. sqlc checks queries.sql against the real
// schema: ../schema.sql and then ../migrations. Change queries.sql or add a
// migration, then run go generate; never edit db.go, models.go or
// queries.sql.go.
//
// The page reads, the counts and the picks by filter build their WHERE clause
// at run time. sqlc cannot type that, so they stay in internal/gateway/friction.go.
package friction

//go:generate sh ../../../scripts/sqlc.sh generate
