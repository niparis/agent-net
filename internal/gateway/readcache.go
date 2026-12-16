package gateway

import (
	"context"
	"slices"
	"sync"

	"github.com/niparis/agent-net/internal/org"
	"github.com/niparis/agent-net/internal/sqlitecache"
)

// readCache keeps the result of a read for as long as the tables it read have
// not been written. The gateway reads the same graph and settings for every
// prompt of every session and for every poll of the TUI, and a write to one of
// those tables is much rarer than the reads. The sqlitecache connector counts
// the statements that change each table (a trigger's writes included); a
// cached result is current while the count of every table it read is the same
// as when it was read. A write to another table does not touch it.
type readCache struct {
	mu sync.Mutex
	m  map[string]cachedRead
	// flights are the loads that are running now.
	flights map[flightKey]*readFlight
}

type flightKey struct {
	key    string
	stamp  uint64
	second int64
}

type readFlight struct {
	tables []string
	done   chan struct{}
	// waiting counts the callers that wait for done, under readCache.mu.
	waiting int
	// ran is false after a load that panicked, so its result is not one.
	ran   bool
	value any
	err   error
	// reads is what a recorded load has read, complete once done is closed.
	reads *sqlitecache.ReadRecorder
}

type cachedRead struct {
	// tables is the key set the stamp was read for. A stamp is a sum of
	// counters, and the stamps of two key sets can be the same number while one
	// set has moved, so an entry must not answer for another set.
	tables []string
	stamp  uint64
	second int64
	value  any
	// reads is what a recorded load read, for the reads that take this value.
	reads *sqlitecache.ReadRecorder
}

// tableUnion joins lists of table names into one sorted list without
// repeats. Names are lower case. The body lives in internal/org.
func tableUnion(lists ...[]string) []string { return org.TableUnion(lists...) }

// columnKeyTables are the tables a recorded read is kept under column by
// column: heartbeats and status reports rewrite their rows all day, mostly in
// columns a read does not show. Every other table is named whole.
var columnKeyTables = map[string]bool{"sessions": true, "nodes": true, "agents": true, "repos": true, "gateway_state": true}

// readRecorded returns the value kept under key if nothing its load read has
// been written since, and otherwise calls load and keeps its value. The value
// is shared: callers that may change it must copy it (see copyOf).
//
// What load reads is not declared: it is recorded from its statements, as
// SQLite's authorizer told them (see sqlitecache.ReadRecorder). So load must
// run every statement with the context it is given, through db.ForRead, a
// transaction begun with it, or a read of its own that takes it. A statement
// that runs without it is a stale read;
// TestRecordedReadsMatchWhatRunsAndTheHandKeptTables fails on one. A kept read
// inside another one adds what it read to the outer recorder, kept or not.
//
// A read that depends on the time, such as a window of the last day or a
// decay, passes timed=true: its value is kept for the second it was read in,
// by the store's clock, and not longer.
//
// The keys are known only when load ends, so a value is kept only if no write
// at all ran while load did, and if every statement's tables are known.
//
// Callers that ask for the same key while a load runs, with no write since it
// started, wait for it and share its result. load must not read its own key.
func (s *Store) readRecorded(ctx context.Context, key string, timed bool, load func(context.Context) (any, error)) (any, error) {
	if s.connector == nil {
		return load(ctx)
	}
	rec := sqlitecache.NewReadRecorder()
	v, reads, err := s.keep(key, nil, rec, timed, func() (any, error) {
		return load(sqlitecache.WithReadRecorder(ctx, rec))
	})
	sqlitecache.ReadRecorderFrom(ctx).Merge(reads)
	return v, err
}

// readThrough is readRecorded for a load whose tables the caller names: the
// value is kept until one of them is written. An empty set means any write to
// the database. A key may name one column of a table, as table.column (see
// sqlitecache.Stamp).
func (s *Store) readThrough(key string, tables []string, timed bool, load func() (any, error)) (any, error) {
	if s.connector == nil {
		return load()
	}
	v, _, err := s.keep(key, tables, nil, timed, load)
	return v, err
}

// keep is the cache under both. rec is nil for a load with declared tables,
// and otherwise the recorder load fills. It returns, with the value, what was
// read to make it, when a recorder made it.
func (s *Store) keep(key string, tables []string, rec *sqlitecache.ReadRecorder, timed bool, load func() (any, error)) (any, *sqlitecache.ReadRecorder, error) {
	var second int64
	if timed {
		second = s.now().Unix()
	}
	// With no tables this is the count of all writes, which is what a recorded
	// load is checked against.
	stamp := s.readStamp(tables)
	fk := flightKey{key, stamp, second}
	s.rc.mu.Lock()
	if e, ok := s.rc.m[key]; ok && e.second == second && s.current(e, tables, stamp) {
		s.rc.mu.Unlock()
		return e.value, e.reads, nil
	}
	running := s.rc.flights[fk]
	if running != nil && slices.Equal(running.tables, tables) {
		running.waiting++
		s.rc.mu.Unlock()
		<-running.done
		if !running.ran {
			return s.keep(key, tables, rec, timed, load)
		}
		if running.err != nil {
			return nil, running.reads, running.err
		}
		return running.value, running.reads, nil
	}
	own := &readFlight{tables: tables, done: make(chan struct{}), reads: rec}
	// A running load of another table set keeps its place; this one runs alone.
	if running == nil {
		if s.rc.flights == nil {
			s.rc.flights = map[flightKey]*readFlight{}
		}
		s.rc.flights[fk] = own
	}
	s.rc.mu.Unlock()
	// Deferred, so a load that panics does not leave its callers waiting.
	defer func() {
		entry := cachedRead{tables: tables, stamp: stamp, second: second, value: own.value, reads: rec}
		keep := own.ran && own.err == nil
		switch {
		case !keep:
		case rec == nil:
			keep = s.readStamp(tables) == stamp
		case rec.Unknown():
			keep = false
		default:
			// The stamp of the keys first, then the count of all writes: a write
			// that the stamp already holds has moved that count.
			entry.tables = rec.Keys(columnKeyTables)
			entry.stamp = s.readStamp(entry.tables)
			keep = s.connector.Writes() == stamp
		}
		s.rc.mu.Lock()
		if s.rc.flights[fk] == own {
			delete(s.rc.flights, fk)
		}
		if keep {
			if s.rc.m == nil {
				s.rc.m = map[string]cachedRead{}
			}
			s.rc.m[key] = entry
		}
		s.rc.mu.Unlock()
		close(own.done)
	}()
	own.value, own.err = load()
	own.ran = true
	if own.err != nil {
		return nil, rec, own.err
	}
	return own.value, rec, nil
}

// current says whether the kept entry still answers. A recorded entry answers
// while its own keys have not moved. An entry of declared tables must have been
// kept for the same set, with the stamp the caller read.
func (s *Store) current(e cachedRead, tables []string, stamp uint64) bool {
	if e.reads != nil {
		return e.stamp == s.readStamp(e.tables)
	}
	return e.stamp == stamp && slices.Equal(e.tables, tables)
}

// readStamp is the number that tells whether the tables were written.
func (s *Store) readStamp(tables []string) uint64 {
	if len(tables) == 0 {
		return s.connector.Writes()
	}
	return s.connector.Stamp(tables...)
}

// copyOf returns a copy of v that shares no slice, map or pointer with it.
// The body lives in internal/org.
func copyOf[T any](v T) T { return org.CopyOf(v) }
