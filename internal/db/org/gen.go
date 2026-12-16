// Package org holds the fixed-shape SQL of the org domain (charters, scopes,
// places and the small lookups the gateway's org store makes), and the Go code
// that sqlc writes from it. sqlc checks queries.sql against the real schema:
// ../schema.sql and then ../migrations. Change queries.sql or add a migration,
// then run go generate; never edit db.go, models.go or queries.sql.go.
//
// The queries in dynamic.go are built at run time, or take the narrow querier
// the gateway itself passes. sqlc cannot type either, so they are written by
// hand.
package org

//go:generate sh ../../../scripts/sqlc.sh generate
