package gateway

import (
	"context"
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
	done chan struct{}
	// waiting counts the callers that wait for done, under readCache.mu.
	waiting int
	// ran is false after a load that panicked, so its result is not one.
	ran   bool
	value any
	err   error
	// reads is what the load has read, complete once done is closed.
	reads *sqlitecache.ReadRecorder
}

type cachedRead struct {
	// keys are what the load read, as keys for sqlitecache.Stamp. The value
	// answers while the stamp of these keys is the same as when it was kept.
	keys   []string
	stamp  uint64
	second int64
	value  any
	// reads is what the load read, for the reads that take this value.
	reads *sqlitecache.ReadRecorder
}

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
// that runs without it is a stale read; TestKeptReadsRecordEveryStatement
// fails on one. A kept read inside another one adds what it read to the outer
// recorder, kept or not.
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
	v, reads, err := s.keep(key, rec, timed, func() (any, error) {
		return load(sqlitecache.WithReadRecorder(ctx, rec))
	})
	sqlitecache.ReadRecorderFrom(ctx).Merge(reads)
	return v, err
}

// keep is the cache under readRecorded. rec is the recorder load fills. It
// returns, with the value, what was read to make it.
func (s *Store) keep(key string, rec *sqlitecache.ReadRecorder, timed bool, load func() (any, error)) (any, *sqlitecache.ReadRecorder, error) {
	var second int64
	if timed {
		second = s.now().Unix()
	}
	// The count of all writes is what a load is checked against until its keys
	// are known.
	stamp := s.connector.Writes()
	fk := flightKey{key, stamp, second}
	s.rc.mu.Lock()
	if e, ok := s.rc.m[key]; ok && e.second == second && s.current(e) {
		s.rc.mu.Unlock()
		return e.value, e.reads, nil
	}
	if running := s.rc.flights[fk]; running != nil {
		running.waiting++
		s.rc.mu.Unlock()
		<-running.done
		if !running.ran {
			return s.keep(key, rec, timed, load)
		}
		if running.err != nil {
			return nil, running.reads, running.err
		}
		return running.value, running.reads, nil
	}
	own := &readFlight{done: make(chan struct{}), reads: rec}
	if s.rc.flights == nil {
		s.rc.flights = map[flightKey]*readFlight{}
	}
	s.rc.flights[fk] = own
	s.rc.mu.Unlock()
	// Deferred, so a load that panics does not leave its callers waiting.
	defer func() {
		entry := cachedRead{stamp: stamp, second: second, value: own.value, reads: rec}
		keep := own.ran && own.err == nil
		switch {
		case !keep:
		case rec.Unknown():
			keep = false
		default:
			// The stamp of the keys first, then the count of all writes: a write
			// that the stamp already holds has moved that count.
			entry.keys = rec.Keys(columnKeyTables)
			entry.stamp = s.readStamp(entry.keys)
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

// current says whether the kept entry still answers: its keys have not moved.
func (s *Store) current(e cachedRead) bool {
	return e.stamp == s.readStamp(e.keys)
}

// readStamp is the number that tells whether the tables were written. With no
// keys it is the count of all writes.
func (s *Store) readStamp(keys []string) uint64 {
	if len(keys) == 0 {
		return s.connector.Writes()
	}
	return s.connector.Stamp(keys...)
}

// advanceColumns advances cached entries when an exclusive write-behind commit
// changed only the given table.column keys. If any other write touched an
// entry's keys, its stamp no longer equals cur - delta and it stays stale.
func (s *Store) advanceColumns(deltas map[string]uint64) {
	if s.connector == nil || len(deltas) == 0 {
		return
	}
	s.rc.mu.Lock()
	defer s.rc.mu.Unlock()
	for k, e := range s.rc.m {
		var d uint64
		for _, key := range e.keys {
			d += deltas[key]
		}
		if d == 0 {
			continue
		}
		cur := s.readStamp(e.keys)
		if cur >= d && e.stamp == cur-d {
			e.stamp = cur
			s.rc.m[k] = e
		}
	}
}

// copyOf returns a copy of v that shares no slice, map or pointer with it.
// The body lives in internal/org.
func copyOf[T any](v T) T { return org.CopyOf(v) }
