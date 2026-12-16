// Package sessions holds the SQL of the sessions domain: the sessions and
// agent_loops tables. sqlc writes the Go code of the statements with a fixed
// shape from queries.sql, checked against the real schema: ../schema.sql and
// then ../migrations. Change queries.sql or add a migration, then run go
// generate; never edit db.go, models.go or queries.sql.go.
//
// The statements built at run time, and the ones with a planner hint, are in
// dynamic.go.
package sessions

//go:generate sh ../../../scripts/sqlc.sh generate
