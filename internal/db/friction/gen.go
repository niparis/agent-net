// Package friction holds the fixed-shape SQL of the friction table, and the Go
// code that sqlc writes from it. Change queries.sql or schema.sql, then run
// go generate; never edit db.go, models.go or queries.sql.go.
//
// The page reads, the counts and the picks by filter build their WHERE clause
// at run time. sqlc cannot type that, so they stay in internal/gateway/friction.go.
package friction

// The sqlc version is pinned in this directive. go run builds sqlc from the
// module cache, so go.mod and go.sum of agent-net do not change.
//go:generate go run github.com/sqlc-dev/sqlc/cmd/sqlc@v1.31.1 generate
