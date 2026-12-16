package sqlitecache

import (
	"context"
	"strings"
	"sync"
)

// ReadRecorder collects what the statements of one read touch, as SQLite's
// authorizer told at prepare time, so a cache above the connector can keep the
// read under exactly those keys (see Keys).
//
// A statement is recorded when it runs with a context that carries the
// recorder, or inside a transaction started with such a context. A nil
// *ReadRecorder records nothing.
type ReadRecorder struct {
	mu      sync.Mutex
	reads   map[string]struct{}
	cols    map[string]struct{} // table.column
	unknown bool
}

type readRecorderKey struct{}

// NewReadRecorder returns an empty recorder.
func NewReadRecorder() *ReadRecorder { return &ReadRecorder{} }

// WithReadRecorder returns ctx carrying r.
func WithReadRecorder(ctx context.Context, r *ReadRecorder) context.Context {
	return context.WithValue(ctx, readRecorderKey{}, r)
}

// ReadRecorderFrom returns the recorder ctx carries, or nil.
func ReadRecorderFrom(ctx context.Context) *ReadRecorder {
	r, _ := ctx.Value(readRecorderKey{}).(*ReadRecorder)
	return r
}

// note records one statement. info is nil when the connector does not know the
// statement's tables.
func (r *ReadRecorder) note(info *stmtInfo) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if info == nil {
		r.unknown = true
		return
	}
	for _, t := range info.reads {
		addName(&r.reads, t)
	}
	for _, c := range info.readColumns {
		addName(&r.cols, c)
	}
}

// Merge adds what o recorded to r: a read that takes a kept value of another
// read depends on everything that read did.
func (r *ReadRecorder) Merge(o *ReadRecorder) {
	if r == nil || o == nil || r == o {
		return
	}
	// Copied first, so the two locks are never held together.
	reads, cols, unknown := o.Reads(), o.ReadColumns(), o.Unknown()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, t := range reads {
		addName(&r.reads, t)
	}
	for _, c := range cols {
		addName(&r.cols, c)
	}
	r.unknown = r.unknown || unknown
}

// Unknown says that a statement ran whose tables are not known, so no set of
// keys covers what was read.
func (r *ReadRecorder) Unknown() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.unknown
}

// Reads is the sorted names of the tables read.
func (r *ReadRecorder) Reads() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return sortedNames(r.reads)
}

// ReadColumns is the sorted table.column names of the columns read.
func (r *ReadRecorder) ReadColumns() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return sortedNames(r.cols)
}

// Keys is what was read, as keys for Stamp: table.column for the tables in
// colTables, and the table for every other one. A table of colTables that was
// read through no column (a count of rows) is named whole. The JSON table
// functions read a bound value, not a stored table, and are left out.
func (r *ReadRecorder) Keys(colTables map[string]bool) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	keys := map[string]struct{}{}
	byColumn := map[string]bool{}
	for c := range r.cols {
		if t, _, _ := strings.Cut(c, "."); colTables[t] {
			addName(&keys, c)
			byColumn[t] = true
		}
	}
	for t := range r.reads {
		if !byColumn[t] && t != "json_each" && t != "json_tree" {
			addName(&keys, t)
		}
	}
	return sortedNames(keys)
}
