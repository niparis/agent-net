# 0232 - the v0.6 schema baseline moves to version 280

Date: 2026-12-16

Status: Approved by the owner ("Yes, drop and reset"). This is step 2 of the
database reset; [0231](0231-drop-the-dead-schema.md) is step 1.

## Context

[Decision 0202](0202-v06-schema-baseline.md) squashed migrations 1 to 261 into
`internal/gateway/schema.sql`. Migrations 262 to 280 then shipped as ordinary
append-only steps. Migration 280 dropped the dead schema and is live on the
gateway and every node, all at schema version 280. The 19 steps after the
baseline and their one-time code are now dead weight, exactly as the 261 steps
were in v0.6.

## Decision

1. **The baseline moves to 280.** `internal/gateway/schema.sql` is the schema
   that the 280 steps make, and the rows they seed: the CTO agent with its
   default charter and scopes, the `gateway_state` markers including
   `settings_revision`, and no `graph_history` rows, because that table is
   gone. It was taken from a new database at commit `91d3250539`, statement by
   statement in the order SQLite keeps them. The binary embeds it.
2. **How a store opens.** `migrate` reads the version of the file and:
   - refuses a file newer than the baseline plus the steps after it, as before;
   - refuses a file at a version from 1 to 279, without changing it, and says
     to install v0.6.81 first;
   - gives an empty file the baseline in one transaction and records version
     280;
   - runs each step after the baseline in order. `migrations[0]` makes version
     281, and `migrations` is empty until a release adds one.
3. **The baseline never changes again.** `testdata/schema.lock` holds the
   SHA-256 of `schema.sql`, and `TestBaselineSchemaIsLocked` fails when it
   changes. A schema change is a new step at the end of `migrations`.
4. **The lock keeps its history.** The first 280 lines of
   `testdata/migrations.lock` stay as they are. The step `migrations[i]` is
   locked at line 281+i. `TestMigrationsLockExtendsBase` still compares the
   lock with the default branch, so the lock may only grow at the end.
5. **Proof that nothing changed.** `testdata/schema_v280.golden` lists every
   entry of `sqlite_master` of a new database made by the 280 steps at
   `91d3250539`. `TestBaselineSchemaMatchesTheMigratedV280Schema` makes a new
   database from `schema.sql` and compares it entry by entry.
   `scripts/schema-baseline-proof.sh` starts the real binary on a new store, a
   version 280 store, a version 279 store and a version 261 store, and checks
   that the first two open (the 280 one with no backup) and the last two are
   refused untouched with the message above.
6. **The one-time code goes.** The 19 step texts, `vacuumAfterVersion` and
   `vacuumAfterUpgrade`, and the replay tests and their helpers are removed.
   The weekly `MaybeVacuum`, the upgrade backup and the start-up repairs that
   run on each open stay.
7. **No schema change.** This change moves the baseline only. The leftovers
   that 0231 kept on purpose (`friction.digest_id` and its covering indexes,
   `messages.worker_side`, `worker_lifecycle` and `pair_gid` with their
   triggers, `graph_outcomes.reply_id`) stay for step 281.

## Upgrade and rollback

- A machine at v0.6.81 upgrades to this release with no schema change: the
  file is already at version 280.
- A file older than v0.6.81 is refused with this error: `gateway.db schema
  version N is older than this agent-net can upgrade (needs 280); install
  agent-net v0.6.81, start the gateway once so it upgrades the file, then
  install this version`. Nothing in the file changes.
- To roll back from this release to v0.6.81 while no step after the baseline
  has shipped, install v0.6.81. It opens the version 280 file as its own.
  After a later release adds step 281, roll back by restoring the automatic
  backup taken before that upgrade, as for any schema change.

## What this does not do

- It does not change a live table, column, index, trigger or seeded row.
- It does not change the daemon's own `daemon.db` migrations, which are out of
  scope.
