// Package delivery holds the SQL of the delivery tables (delivery_changes,
// delivery_revisions, delivery_evidence, delivery_step_tasks and
// delivery_test_runs), and the Go code that sqlc writes from it. sqlc checks
// queries.sql against the real schema: ../schema.sql and then ../migrations.
// Change queries.sql or add a migration, then run go generate; never edit
// db.go, models.go or queries.sql.go.
//
// A statement that Go builds from shared fragments cannot go through sqlc. Those
// statements are in dynamic.go, with the fragments in fragments.go.
package delivery

//go:generate sh ../../../scripts/sqlc.sh generate
