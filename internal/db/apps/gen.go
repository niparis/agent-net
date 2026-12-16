// Package apps holds the SQL of the apps domain: the apps and app_tokens
// tables, and the oauth_pending, oauth_codes and oauth_attempts tables of the
// sign-in that creates them. sqlc writes the Go code of these statements from
// queries.sql, checked against the real schema: ../schema.sql and then
// ../migrations. Change queries.sql or add a migration, then run go generate;
// never edit db.go, models.go or queries.sql.go.
//
// The token values never reach this package: callers look a token up by the
// SHA-256 hash they compute, exactly as they did before the move.
package apps

//go:generate sh ../../../scripts/sqlc.sh generate
