package gateway

import (
	"sync"
	"time"

	dbnodes "github.com/niparis/agent-net/internal/db/nodes"
	dbsessions "github.com/niparis/agent-net/internal/db/sessions"
	"github.com/niparis/agent-net/internal/protocol"
)

// sessionStableColumns are the sessions columns (besides inserts/deletes, which
// sqlitecache tracks via its wide counter for any column key) that a heartbeat
// write-behind never modifies. A change to any of these forces the next
// session.upsert to take the full synchronous path.
var sessionStableColumns = []string{
	"sessions.online",
	"sessions.status",
	"sessions.waiting",
	"sessions.name",
	"sessions.title",
	"sessions.cwd",
	"sessions.pid",
	"sessions.delivery",
	"sessions.mode",
	"sessions.model",
	"sessions.worker",
	"sessions.worker_title",
	"sessions.worker_run_active",
	"sessions.repo_root",
	"sessions.repo_project",
	"sessions.repo_remote",
	"sessions.repo_branch",
	"sessions.repo_worktree",
	"sessions.repo_description",
	"sessions.repo_id",
	"sessions.agent_id",
	"sessions.no_project",
	"sessions.graph_excluded",
	"sessions.limited_until",
	"sessions.limited_reason",
	"sessions.idle_compacted_at",
	"sessions.tools_version",
	"sessions.tools_old",
	"sessions.archived_at",
	"sessions.harness_lost",
	"sessions.warning",
	"sessions.worker_stopped_at",
	"sessions.replaced_by",
	"sessions.closed_at",
}

// heartbeatFlushColumns are the only columns the write-behind flusher updates.
var heartbeatFlushColumns = []string{
	"sessions.last_seen",
	"sessions.last_active",
	"sessions.harness_activity",
	"nodes.seen_at",
}

// heartbeatCoalesce batches bursts of heartbeats into a single SQLite write
// transaction without making callers wait.
const heartbeatCoalesce = time.Second

type sessionHeartbeat struct {
	lastSeen        int64
	lastActive      int64
	harnessActivity int64
}

func (a sessionHeartbeat) merge(b sessionHeartbeat) sessionHeartbeat {
	return sessionHeartbeat{
		lastSeen:        max(a.lastSeen, b.lastSeen),
		lastActive:      max(a.lastActive, b.lastActive),
		harnessActivity: max(a.harnessActivity, b.harnessActivity),
	}
}

func (a sessionHeartbeat) coveredBy(flushed sessionHeartbeat) bool {
	return a.lastSeen <= flushed.lastSeen &&
		a.lastActive <= flushed.lastActive &&
		a.harnessActivity <= flushed.harnessActivity
}

// writeBehind batches session heartbeat and node seen_at writes off the caller
// path. mu is a leaf lock: it is never held across a database call.
type writeBehind struct {
	mu              sync.Mutex
	pendingSessions map[string]sessionHeartbeat
	pendingNodes    map[string]int64
	overlaySessions map[string]sessionHeartbeat
	overlayNodes    map[string]int64

	notify    chan struct{}
	stop      chan struct{}
	done      chan struct{}
	startOnce sync.Once
	stopOnce  sync.Once
	started   bool
}

func (s *Store) startWriteBehind() {
	w := &s.wb
	w.startOnce.Do(func() {
		w.notify = make(chan struct{}, 1)
		w.stop = make(chan struct{})
		w.done = make(chan struct{})
		w.started = true
		go w.run(s)
	})
}

// stopWriteBehind stops the flusher. When flush is true it waits for pending
// updates to flush; closeForExit passes false so shutdown never hangs on a
// stalled disk.
func (s *Store) stopWriteBehind(flush bool) {
	w := &s.wb
	w.stopOnce.Do(func() {
		if !w.started {
			return
		}
		close(w.stop)
		if flush {
			<-w.done
		}
	})
}

func (w *writeBehind) signal() {
	if !w.started {
		return
	}
	select {
	case w.notify <- struct{}{}:
	default:
	}
}

func (w *writeBehind) run(s *Store) {
	defer close(w.done)
	for {
		select {
		case <-w.stop:
			s.flushWriteBehind()
			return
		case <-w.notify:
			// Brief coalesce window so bursts of heartbeats commit together.
			timer := time.NewTimer(heartbeatCoalesce)
			select {
			case <-w.stop:
				timer.Stop()
				s.flushWriteBehind()
				return
			case <-timer.C:
			}
			s.flushWriteBehind()
		}
	}
}

func (s *Store) enqueueSessionHeartbeat(id string, lastSeen, lastActive, harnessActivity int64) {
	hb := sessionHeartbeat{lastSeen: lastSeen, lastActive: lastActive, harnessActivity: harnessActivity}
	w := &s.wb
	w.mu.Lock()
	if w.pendingSessions == nil {
		w.pendingSessions = map[string]sessionHeartbeat{}
	}
	if w.overlaySessions == nil {
		w.overlaySessions = map[string]sessionHeartbeat{}
	}
	w.pendingSessions[id] = w.pendingSessions[id].merge(hb)
	w.overlaySessions[id] = w.overlaySessions[id].merge(hb)
	w.mu.Unlock()
	w.signal()
}

func (s *Store) enqueueNodeSeen(nodeID string, at int64) {
	w := &s.wb
	w.mu.Lock()
	if w.pendingNodes == nil {
		w.pendingNodes = map[string]int64{}
	}
	if w.overlayNodes == nil {
		w.overlayNodes = map[string]int64{}
	}
	if at > w.pendingNodes[nodeID] {
		w.pendingNodes[nodeID] = at
	}
	if at > w.overlayNodes[nodeID] {
		w.overlayNodes[nodeID] = at
	}
	w.mu.Unlock()
	w.signal()
}

func (s *Store) flushWriteBehind() {
	w := &s.wb
	w.mu.Lock()
	sessionsBatch := w.pendingSessions
	nodesBatch := w.pendingNodes
	if len(sessionsBatch) == 0 && len(nodesBatch) == 0 {
		w.mu.Unlock()
		return
	}
	w.pendingSessions = nil
	w.pendingNodes = nil
	w.mu.Unlock()

	restore := func() {
		w.mu.Lock()
		if w.pendingSessions == nil && len(sessionsBatch) > 0 {
			w.pendingSessions = map[string]sessionHeartbeat{}
		}
		for id, hb := range sessionsBatch {
			w.pendingSessions[id] = w.pendingSessions[id].merge(hb)
		}
		if w.pendingNodes == nil && len(nodesBatch) > 0 {
			w.pendingNodes = map[string]int64{}
		}
		for id, at := range nodesBatch {
			if at > w.pendingNodes[id] {
				w.pendingNodes[id] = at
			}
		}
		w.mu.Unlock()
	}

	tx, err := s.db.Begin()
	if err != nil {
		restore()
		return
	}
	defer tx.Rollback()

	// Record column counts inside the exclusive write tx so no other writer
	// can commit between before and after.
	var before map[string]uint64
	if s.connector != nil {
		before = make(map[string]uint64, len(heartbeatFlushColumns))
		for _, col := range heartbeatFlushColumns {
			before[col] = s.connector.Stamp(col)
		}
	}

	for id, hb := range sessionsBatch {
		if _, err := dbsessions.TouchSessionHeartbeat(tx, id, hb.lastSeen, hb.lastActive, hb.harnessActivity); err != nil {
			restore()
			return
		}
	}
	for id, at := range nodesBatch {
		if err := dbnodes.On(tx).SetNodeSeen(stmtCtx, dbnodes.SetNodeSeenParams{At: at, ID: id}); err != nil {
			restore()
			return
		}
	}
	if err := tx.Commit(); err != nil {
		restore()
		return
	}

	if before != nil {
		deltas := make(map[string]uint64, len(heartbeatFlushColumns))
		for _, col := range heartbeatFlushColumns {
			after := s.connector.Stamp(col)
			if after == before[col]+1 {
				deltas[col] = 1
			}
		}
		s.advanceColumns(deltas)
	}

	w.mu.Lock()
	for id, flushed := range sessionsBatch {
		if cur, ok := w.overlaySessions[id]; ok && cur.coveredBy(flushed) {
			delete(w.overlaySessions, id)
		}
	}
	for id, flushed := range nodesBatch {
		if cur, ok := w.overlayNodes[id]; ok && cur <= flushed {
			delete(w.overlayNodes, id)
		}
	}
	w.mu.Unlock()
}

func (s *Store) applySessionHeartbeatOverlay(agents []protocol.AgentView) {
	w := &s.wb
	w.mu.Lock()
	if len(w.overlaySessions) == 0 {
		w.mu.Unlock()
		return
	}
	for i := range agents {
		hb, ok := w.overlaySessions[agents[i].SessionID]
		if !ok {
			continue
		}
		if sec := hb.lastSeen / int64(time.Second); sec > agents[i].LastSeen {
			agents[i].LastSeen = sec
		}
		if sec := hb.lastActive / int64(time.Second); sec > agents[i].LastActive {
			agents[i].LastActive = sec
		}
	}
	w.mu.Unlock()
}

func (s *Store) applyNodeSeenOverlay(nodes []protocol.NodeView) {
	w := &s.wb
	w.mu.Lock()
	if len(w.overlayNodes) == 0 {
		w.mu.Unlock()
		return
	}
	for i := range nodes {
		if at, ok := w.overlayNodes[nodes[i].NodeID]; ok {
			if sec := at / int64(time.Second); sec > nodes[i].LastSeen {
				nodes[i].LastSeen = sec
			}
		}
	}
	w.mu.Unlock()
}

func (s *Store) nodeSeenOverlay(nodeID string) int64 {
	w := &s.wb
	w.mu.Lock()
	at := w.overlayNodes[nodeID]
	w.mu.Unlock()
	return at
}

// sessionsStableStamp returns the sqlitecache stamp of all non-heartbeat
// sessions columns.
func (s *Store) sessionsStableStamp() uint64 {
	return s.readStamp(sessionStableColumns)
}
