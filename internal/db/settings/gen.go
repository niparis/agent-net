// Package settings holds the SQL of the settings domain: the setting values,
// the delivery graph edges they read, the lead of each repo, the live checks
// that a setting address needs, and the owner's values and gateway state. sqlc
// writes the Go code from queries.sql, checked against the real schema:
// ../schema.sql and then ../migrations. Change queries.sql or add a migration,
// then run go generate; never edit db.go, models.go or queries.sql.go.
//
// The queries in dynamic.go are built at run time, or take the narrow querier
// the gateway itself passes. sqlc cannot type either, so they are written by
// hand.
package settings

//go:generate sh ../../../scripts/sqlc.sh generate
