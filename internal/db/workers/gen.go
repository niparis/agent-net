// Package workers holds the fixed-shape SQL of the workers domain: model
// prices, pick rows and their quota read, assessments, defects, runs and the
// worker columns of a session. sqlc writes the Go code from queries.sql,
// checked against the real schema: ../schema.sql and then ../migrations.
// Change queries.sql or add a migration, then run go generate; never edit
// db.go, models.go or queries.sql.go.
//
// A few statements build their SQL at run time: the pick rows insert from a
// column list the picker keeps in one place, so they are in dynamic.go.
package workers

//go:generate sh ../../../scripts/sqlc.sh generate
