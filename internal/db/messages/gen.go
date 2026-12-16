// Package messages holds the SQL of the messages domain: the messages,
// deliveries and delivery_retries tables. sqlc writes the Go code of the
// statements with a fixed shape from queries.sql, checked against the real
// schema: ../schema.sql and then ../migrations. Change queries.sql or add a
// migration, then run go generate; never edit db.go, models.go or
// queries.sql.go.
//
// The reads that select message rows share SelectSQL and often a WHERE clause
// built at run time, and the plan statements carry a planner hint. sqlc cannot
// type those, so they are in dynamic.go.
package messages

//go:generate sh ../../../scripts/sqlc.sh generate
