# 0231 - Drop the dead schema

Date: 2026-12-16

Status: Approved by the owner ("Yes, drop and reset"). This is step 1. Step 2
resets the migration baseline.

## Decision

Migration 280 drops every table and column that no code reads or writes
after the deletion waves of v0.6.52 to v0.6.78, then the open VACUUMs the file
once.

Tables: `setting_history`, `charter_drafts`, `graph_history`,
`member_blocked_notices`, `project_bar_rules`, `standing_orders`,
`standing_orders_fts` and `standing_order_history`.

Columns: the dead ones of `repos`, `agents`, `worker_starts`, `oauth_pending`,
`messages`, `delivery_step_tasks`, `delivery_changes`,
`worker_runs`, `sessions` and `graph_outcomes`. The step lists them.

The settings revision used to fall back to `setting_history`. The step copies
the last revision of that table into `gateway_state` first, and the
`merger_removed` trigger bumps the `gateway_state` row instead of writing a
history row.

## Kept

- `friction.digest_id`: no code reads it, but it must stay until the re-baseline.
  The three covering indexes (`friction_read`, `friction_project_id`,
  `friction_area_id`) hold every other column. With `digest_id` gone they
  would equal the whole table, and SQLite then walks the table by rowid
  instead of the index, which breaks `TestFrictionFindUsesCoveringIndex`. The
  re-baseline drops the column and the redundant indexes together.
- `messages.worker_side`, `worker_lifecycle` and `pair_gid`: the thread
  triggers and indexes still use them. They leave with the re-baseline.
- `graph_outcomes.reply_id`: a primary key column of a table the owner-words
  check reads. SQLite cannot drop it.
- `nodes.code_hash` and `messages.hold_kind`, `hold_until`, `is_order` and
  `progress_until`: `store.go` still reads and writes them.

## Vacuum

VACUUM cannot run inside the transaction of a step. `openStoreWith` calls
`vacuumAfterUpgrade` after the steps. It runs once, for a file that was below
version 280 and is at or above it now. A new file is skipped. A failed vacuum
is logged and does not stop the open: the weekly `MaybeVacuum` frees the pages
later. The upgrade backup of the old file already exists.

The re-baseline of [decision 0232](0232-v06-schema-baseline-at-280.md) removed
`vacuumAfterUpgrade`: a file at version 280 has no step to cross any more, so
only the weekly `MaybeVacuum` runs.
