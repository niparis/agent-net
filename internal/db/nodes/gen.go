// Package nodes holds the SQL of the nodes domain: the nodes, projects,
// mcp_servers and events tables, and the repos names the gateway shows for
// projects. sqlc checks queries.sql against the real schema: ../schema.sql and
// then ../migrations. Change queries.sql or add a migration, then run go
// generate; never edit db.go, models.go or queries.sql.go.
//
// The statements in dynamic.go are built at run time or read a pragma, which
// sqlc cannot type, so they are written by hand.
package nodes

//go:generate sh ../../../scripts/sqlc.sh generate
