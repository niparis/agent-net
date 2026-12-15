# 0229 - Flat settings and machine capabilities

Date: 2026-12-16

Status: Approved by the owner.

## Decision

A more specific setting overrides a wider one. Changing a network value does
not rewrite repo or agent values. Settings targets use their kind and ID.
Settings changes no longer keep a history or support undo. Existing history and
settings token columns stay in the database. The first new revision starts
beyond the last old history revision and is kept in gateway state.

Each machine has `machines.tags`, an empty set by default, and
`machines.reserved`, false by default. These values use the machine ID as
scope. A machine can be selected by hostname or ID. An ambiguous hostname is
not resolved automatically. These settings record capabilities for future
scheduling; this change does not add scheduling behavior.

## Consequences

An append-only migration permits machine values and preserves existing rows.
Older history remains on disk and is not shown. A shipped merger removal
trigger still adds a legacy marker. The new revision advances when session
cleanup changes merger routing. The CTO and owner
can set a value again when they want to reverse a change.
