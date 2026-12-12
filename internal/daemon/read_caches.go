package daemon

import (
	"context"
	"sync"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// The owner's screens poll a few reads that change only when someone acts.
// Reading them once and keeping the answer until the topic that carries the
// change moves keeps every poll off the gateway.

const (
	// workersViewCacheFor is how long a worker panel's answer is kept when the
	// daemon has no workers topic version to invalidate it.
	workersViewCacheFor = 5 * time.Second
	// workersViewTopicCacheFor is the fallback lifetime when a topic version is
	// known: the version moves on every worker change, so the time only keeps a
	// version that never moves from holding an answer forever.
	workersViewTopicCacheFor = 30 * time.Second
	// ctoOnNodeCacheFor keeps the answer to "does this node hold the CTO" for
	// the session text poll. The enter path reads it live, since a stale answer
	// could start a second CTO.
	ctoOnNodeCacheFor = 10 * time.Second
)

type workersViewEntry struct {
	result      *protocol.WorkersResult
	at          time.Time
	version     uint64
	haveVersion bool
}

type workersViewCache struct {
	mu      sync.Mutex
	entries map[string]workersViewEntry
}

func (c *workersViewCache) get(key string) (workersViewEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	return e, ok
}

func (c *workersViewCache) put(key string, e workersViewEntry) {
	c.mu.Lock()
	if c.entries == nil {
		c.entries = map[string]workersViewEntry{}
	}
	c.entries[key] = e
	// A session that has stopped polling must not hold a row for good. Entries
	// past the topic lifetime are as old as a moved topic and are dropped.
	for k, old := range c.entries {
		if e.at.Sub(old.at) >= workersViewTopicCacheFor {
			delete(c.entries, k)
		}
	}
	c.mu.Unlock()
}

// fresh tells whether the entry still answers the caller: the workers topic
// has not moved since it was read, and it is not older than its lifetime.
func (e workersViewEntry) fresh(now time.Time, version uint64, haveVersion bool) bool {
	life := workersViewCacheFor
	if haveVersion {
		if !e.haveVersion || version != e.version {
			return false
		}
		life = workersViewTopicCacheFor
	}
	return now.Sub(e.at) < life
}

func cloneWorkersResult(r *protocol.WorkersResult) *protocol.WorkersResult {
	out := *r
	out.Workers = append([]protocol.WorkerView(nil), r.Workers...)
	out.Queued = append([]protocol.QueuedWorker(nil), r.Queued...)
	return &out
}

type ctoNodeCache struct {
	mu  sync.Mutex
	at  time.Time
	on  bool
	set bool
}

func (c *ctoNodeCache) get(now time.Time) (bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.set || now.Sub(c.at) >= ctoOnNodeCacheFor {
		return false, false
	}
	return c.on, true
}

func (c *ctoNodeCache) put(on bool, now time.Time) {
	c.mu.Lock()
	c.at, c.on, c.set = now, on, true
	c.mu.Unlock()
}

// ctoOnThisNodeCached answers the session text poll without a gateway read for
// every second of the CTO timeline. Only a known answer is kept.
func (d *Daemon) ctoOnThisNodeCached(ctx context.Context) bool {
	now := time.Now()
	if on, ok := d.ctoOnNode.get(now); ok {
		return on
	}
	on, known := d.ctoNodeMatch(ctx)
	if known && ctx.Err() == nil {
		d.ctoOnNode.put(on, now)
	}
	return on
}
