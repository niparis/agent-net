# 0202 - v0.6 starts the gateway schema from one baseline

Date: 2026-11-28
Status: Built. The owner approved it as cut #4 of the v0.6 simplification.
Superseded for the baseline number by decision
[0232](0232-v06-schema-baseline-at-280.md).

## Context

Up to v0.5.185 the gateway built its database with 261 migrations, applied in order. The list was append-only: a shipped step never changed (rule B5, `testdata/migrations.lock`). Over time the list and its helpers grew large:

- `store.go` held the 261 steps and a `migrate` function of about 1,670 lines. Most of that function was special code for single steps: columns added only when missing, rows moved before a table was dropped, one-time seeds and cutovers.
- About 30 more files held step text and the Go code of folds, backfills, cutovers and repairs that each ran once.
- Many tests rewound `schema_version` and replayed steps against tables that later steps had dropped. They needed their own helpers to put those tables back.
- A new database ran all 261 steps. It took about 1.1 seconds to open, and much longer under the race detector.

All live machines and the gateway were at schema version 261 (v0.5.185). No live database needs the old steps any more.

## Decision

1. **One baseline file.** `internal/gateway/schema.sql` is the schema that the 261 steps make, and the rows they seed: the CTO agent with its default charter and scopes, and the `gateway_state` markers. It was taken from a new database at commit `0d663c8bf`, statement by statement in the order SQLite keeps them. The binary embeds it.
2. **How a store opens.** `migrate` reads the version of the file and:
   - refuses a file newer than the baseline plus the steps after it, as before;
   - refuses a file at a version from 1 to 260, without changing it, and says to upgrade through v0.5.185 first;
   - gives an empty file the baseline in one transaction and records version 261;
   - runs each step after the baseline in order. `migrations[0]` makes version 262.
3. **The baseline never changes.** `testdata/schema.lock` holds the SHA-256 of `schema.sql`, and `TestBaselineSchemaIsLocked` fails when it changes. A schema change is a new step at the end of `migrations`, as before.
4. **The lock keeps its history.** The first 261 lines of `testdata/migrations.lock` stay as they are. The step `migrations[i]` is locked at line 262+i. `TestMigrationsLockExtendsBase` still compares the lock with the default branch, so the lock may only grow at the end.
5. **Proof that nothing changed.** `testdata/schema_v261.golden` lists every entry of `sqlite_master` of a new database made by the 261 steps at `0d663c8bf`. `TestBaselineSchemaMatchesTheMigratedV261Schema` makes a new database from `schema.sql` and compares it entry by entry. No table, column, index, trigger or full text table changed.
6. **The one-time code goes.** The step text, the folds, backfills, cutovers and repairs that only a step called, their marker constants, `MigrationVersion`, and the replay tests and their helpers are removed. Two start-up backfills that ran once and then set a done marker (`rework_backfill_done` and `task_rework_backfill_done`) are removed too: every live gateway already ran them. Helpers that live code still calls stay. The start-up repairs that run on each open (`repairExternalDone`, `backfillDeliveryTasks`, `retireObsoleteNotices`) stay.
7. **The upgrade backup stays.** Before a step after the baseline runs, the gateway writes the same automatic backup as before. A file that is refused gets no backup, because nothing changes.

## Upgrade and rollback

- A machine at v0.5.185 upgrades to v0.6 with no schema change: the file is already at version 261.
- A file older than v0.5.185 is refused with this error: `gateway.db schema version N is older than this agent-net can upgrade (needs 261); install agent-net v0.5.185, start the gateway once so it upgrades the file, then install this version`. Nothing in the file changes.
- To roll back from v0.6 to v0.5.185 while no step after the baseline has shipped, install v0.5.185. It opens the version 261 file as its own. After a later release adds step 262, roll back by restoring the automatic backup taken before that upgrade, as for any schema change.

## What this does not do

- It does not change a live table, column, index, trigger or seeded row.
- A new database no longer gets the two `gateway_state` rows `rework_backfill_done` and `task_rework_backfill_done`. Nothing reads them now. Live databases keep theirs.
- It does not remove the start-up repairs that run on each open, or `repoFolded`, which a read-only snapshot store still needs.
- It does not change the daemon's own `daemon.db` migrations, which are out of scope.
