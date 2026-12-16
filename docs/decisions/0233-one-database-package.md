# 0233 - one database package, with sqlc for static statements

Date: 2026-12-16

Status: Approved by the owner ("sqlc, after a trial"). The trial moved three
friction statements to sqlc (v0.6.91). This is the foundation; the queries of
each domain move later, one domain at a time.

## Context

The gateway's SQL is spread over `internal/gateway` and the store packages
beside it. The owner approved moving every gateway query into one database
package that uses sqlc.

The trial showed that sqlc works for statements with a fixed shape. It also
showed what was in the way: sqlc could read neither `schema.sql`, whose seed
block used a temp table, nor the migrations, which were Go strings. So the trial
kept a copy of the `friction` table and a test that compared the copy with the
store.

## Decision

1. **The engine is `internal/db`.** It holds the writer and the read pool
   ([0110](0110-read-pool.md)), the open, the WAL checkpointer, the
   vacuum, the migrations, the refusal of files that are too old or too new,
   and the test of whether an open needs an upgrade backup. The gateway's
   `Store` holds a `*db.DB`. The backup folder, with the gateway keys, stays in
   `internal/gateway`.
2. **One schema that sqlc can read.** `internal/db/schema.sql` holds only the
   tables, indexes and triggers of version 280. `internal/db/seed.sql` holds the
   rows. A new file runs both in one transaction. `testdata/schema.lock` holds
   the hash of each. Splitting the file changed its hash once; the schema and
   the rows did not change: `testdata/schema_v280.golden` and
   `testdata/seed_v280.golden` check both.
3. **A migration is a file.** `internal/db/migrations/0281_<name>.sql` makes
   version 281. The hash in `testdata/migrations.lock` is of the file without
   its final newline, so the line for 281 is the same as before. The files are
   append-only, as before.
4. **sqlc for static statements.** Each domain has its own package,
   `internal/db/<domain>`, with its own `sqlc.yaml` that reads
   `../schema.sql` and `../migrations`, so the queries are checked against the
   real schema and there is no copy. `omit_unused_structs` keeps the types of
   other domains out of the package.
5. **Dynamic SQL is written by hand.** A read whose `WHERE` clause is built at
   run time goes in `internal/db/<domain>/dynamic.go`. sqlc cannot type it.
6. **One sqlc version.** `scripts/sqlc.sh` pins it and runs it with `go run`,
   so `go.mod` does not change. CI runs `go generate ./...` and fails when a
   file changes.

## What comes later

Each domain moves in its own change: delivery, workers, messages, sessions and
the rest. After that, the rule checker refuses raw SQL outside `internal/db`,
with no allowlist.

## What this does not do

It changes no table, index, trigger or row, adds no migration and moves no
query. An upgrade or a rollback is the same as without it.
