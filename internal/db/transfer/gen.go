// Package transfer holds the SQL of the transfers table: the file uploads a
// gateway stages for a receiving machine. sqlc writes the Go code of these
// statements from queries.sql, checked against the real schema: ../schema.sql
// and then ../migrations. Change queries.sql or add a migration, then run go
// generate; never edit db.go, models.go or queries.sql.go.
//
// EnrolledNodeCount reads nodes, which no domain package holds yet. It stays
// here because the transfer is the only reader, and it moves with the nodes
// domain.
package transfer

//go:generate sh ../../../scripts/sqlc.sh generate
