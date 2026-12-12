# 0214 - Remove playbooks, struggle signs, quality signals and worker ratings

**Status:** Built

## What the owner said

On 2026-12-12 the owner approved Tier 0 of the audit's removal plan:

> Green light on Tier 0 (#1-6) and Tier 1

The CTO cleared the work.

## What we found

Four features had no reader:

- The playbook notes, written and read only by their own tools.
- The struggle signs, computed at every run end and shown in a few places.
- The free quality signals from a change diff.
- The worker ratings, which the picker never read. The rating ask was one line in an end notice.

## What we do

- Remove the playbook: `agent-net playbook`, `playbook_get`, `playbook_set`, the playbook category of `agent_machines_find`, and the notes in the start result, the machine list and the owner snapshot.
- Remove the struggle signs: the trace readers, the counts on the worker record, the run and the change origin, the notice line, the accept task line, and the `struggle` field of `agent_workers_find detail=full`.
- Remove `internal/quality` and the `worker_visual_reports` plumbing. The step task no longer carries a "quality signals" block. Visual proof stays on the hand-back and in the step task.
- Remove `agent_worker_rate` and the satisfaction ask. The `worker_defects` table, the defect found later path (`worker_defect` for the owner), the brief defect and `defect_auto.go` stay.
- A new migration, version 264, drops the `playbook` and `worker_ratings` tables. The daemon drops its own `worker_visual_reports` table at start.
- The plugins and the generated catalogs lose the removed tool. `agent_worker_rate` and the playbook calls are gone from every catalog.

## Not done

The picker's score is unchanged. It never read the ratings, so removing them changes no choice.

The `worker_runs` columns that held the removed counts stay. Shipped migrations and columns are not rewritten. `worker_runs` keeps its `struggle_*`, `proof_unavailable`, `offered_at` and `rate_asked` columns, unused, because the baseline is append-only.

Decisions [0022](0022-component-graph-and-cto.md) (the playbook part) and [0133](0133-struggle-detector.md) are superseded by this one.
