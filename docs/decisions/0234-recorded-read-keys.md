# 0234 - A cached read records what it reads

Date: 2026-12-16
Status: Built, not yet released. Amends 0107 and 0108.

## Context

Decisions 0107 and 0108 keep a read until one of its declared tables or columns
is written. Each set was written by hand next to the queries. A table missing
from a set is a stale read, and nothing forces the set to follow the code. The
sets also drift the other way: after tables and reads went away, they still
named `agents` for the graph and many `nodes` columns for the agent list.

The connector already knows what each statement reads. SQLite tells it at
prepare time (the authorizer).

## Decision

- **A kept read is kept under what it read.** A `sqlitecache.ReadRecorder`
  travels in the context of a load. Every statement run with that context, or in
  a transaction begun with it, adds its tables and columns. Four reads are kept
  this way: settings, graph, agent list and change list.
- **The load passes its context everywhere.** `db.ForRead` wraps a handle so
  that helpers without a context parameter are recorded too. `org` and
  `delivery` have a `ForRead(ctx)` view of their store.
- **A kept read inside another one adds its reads to the outer one,** on a hit
  and when it joins a running load too.
- **Columns only for tables that heartbeats rewrite:** `sessions`, `nodes`,
  `agents`, `repos` and `gateway_state`. Every other table is named whole. The
  JSON table functions are left out: they read a bound value.
- **The keys are known only after the load, so the race rule is simple:** a
  value is kept only if no write at all ran during the load. A load with a
  statement the connector cannot describe is not kept.

## Consequences

- A new query in a cached load needs no list change. It does need the context:
  a statement without it is a stale read.
  `TestKeptReadsRecordEveryStatement` fails on any statement of a cached load
  that runs without it, on the branches the test store takes.
- A write to any table during a cold load means that value is not kept. Before,
  only a write to a declared table did that.
- The hand-kept table sets are gone. The cache keeps no list of tables, and the
  recorder is checked against the statements alone. The topic map in
  `internal/gateway/topic_events.go` is the one list left: it names what each
  screen topic depends on (0120).
