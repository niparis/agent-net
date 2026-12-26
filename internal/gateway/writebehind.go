package gateway

import (
	"maps"
	"sync"
	"time"

	dbnodes "github.com/niparis/agent-net/internal/db/nodes"
	dbsessions "github.com/niparis/agent-net/internal/db/sessions"
	"github.com/niparis/agent-net/internal/protocol"
)

var sessionStableColumns = []string{
	"sessions.online", "sessions.status", "sessions.waiting", "sessions.name", "sessions.title", "sessions.cwd",
	"sessions.pid", "sessions.delivery", "sessions.mode", "sessions.model", "sessions.worker", "sessions.worker_title",
	"sessions.worker_run_active", "sessions.repo_root", "sessions.repo_project", "sessions.repo_remote", "sessions.repo_branch",
	"sessions.repo_worktree", "sessions.repo_description", "sessions.repo_id", "sessions.agent_id", "sessions.no_project",
	"sessions.graph_excluded", "sessions.limited_until", "sessions.limited_reason", "sessions.idle_compacted_at",
	"sessions.tools_version", "sessions.tools_old", "sessions.archived_at", "sessions.harness_lost", "sessions.warning",
	"sessions.worker_stopped_at", "sessions.replaced_by", "sessions.closed_at",
}

type (
	wbKey struct {
		node bool
		id   string
	}
	wbEntry struct{ lastSeen, lastActive, harnessActivity int64 }
	// writeBehind batches heartbeat and node seen_at writes in one map, flushed every second in one tx.
	writeBehind struct {
		mu      sync.Mutex
		pending map[wbKey]wbEntry
		stop    chan struct{}
		done    chan struct{}
		started bool
	}
)

func (s *Store) startWriteBehind() {
	if s.wb.started {
		return
	}
	s.wb.stop, s.wb.done, s.wb.started = make(chan struct{}), make(chan struct{}), true
	go func() {
		defer close(s.wb.done)
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-s.wb.stop:
				s.flushWriteBehind()
				return
			case <-t.C:
				s.flushWriteBehind()
			}
		}
	}()
}

func (s *Store) stopWriteBehind(flush bool) {
	if !s.wb.started {
		return
	}
	s.wb.started = false
	close(s.wb.stop)
	if flush {
		<-s.wb.done
	}
}

func (s *Store) enqueueWB(node bool, id string, seen, active, activity int64) {
	k := wbKey{node, id}
	s.wb.mu.Lock()
	if s.wb.pending == nil {
		s.wb.pending = map[wbKey]wbEntry{}
	}
	c := s.wb.pending[k]
	s.wb.pending[k] = wbEntry{max(c.lastSeen, seen), max(c.lastActive, active), max(c.harnessActivity, activity)}
	s.wb.mu.Unlock()
}

func (s *Store) flushWriteBehind() {
	s.wb.mu.Lock()
	batch := maps.Clone(s.wb.pending)
	s.wb.mu.Unlock()
	if len(batch) == 0 {
		return
	}
	tx, err := s.db.Begin()
	if err != nil {
		s.logf("writebehind.flush_failed", "err", err)
		return
	}
	defer tx.Rollback()
	for k, hb := range batch {
		if k.node {
			err = dbnodes.On(tx).SetNodeSeen(stmtCtx, dbnodes.SetNodeSeenParams{At: hb.lastSeen, ID: k.id})
		} else {
			_, err = dbsessions.TouchSessionHeartbeat(tx, k.id, hb.lastSeen, hb.lastActive, hb.harnessActivity)
		}
		if err != nil {
			s.logf("writebehind.flush_failed", "err", err)
			return
		}
	}
	if err := tx.Commit(); err != nil {
		s.logf("writebehind.flush_failed", "err", err)
		return
	}
	s.wb.mu.Lock()
	for k, f := range batch {
		if c, ok := s.wb.pending[k]; ok && c.lastSeen <= f.lastSeen && c.lastActive <= f.lastActive && c.harnessActivity <= f.harnessActivity {
			delete(s.wb.pending, k)
		}
	}
	s.wb.mu.Unlock()
}

func (s *Store) applyHeartbeatOverlay(agents []protocol.AgentView, nodes []protocol.NodeView) {
	s.wb.mu.Lock()
	for i := range agents {
		if hb, ok := s.wb.pending[wbKey{id: agents[i].SessionID}]; ok {
			agents[i].LastSeen, agents[i].LastActive = max(agents[i].LastSeen, hb.lastSeen/1e9), max(agents[i].LastActive, hb.lastActive/1e9)
		}
	}
	for i := range nodes {
		if hb, ok := s.wb.pending[wbKey{true, nodes[i].NodeID}]; ok {
			nodes[i].LastSeen = max(nodes[i].LastSeen, hb.lastSeen/1e9)
		}
	}
	s.wb.mu.Unlock()
}

func (s *Store) pendingHeartbeat(id string) (lastSeen, lastActive, harnessActivity int64) {
	s.wb.mu.Lock()
	hb := s.wb.pending[wbKey{id: id}]
	s.wb.mu.Unlock()
	return hb.lastSeen, hb.lastActive, hb.harnessActivity
}

func (s *Store) nodeSeenOverlay(id string) int64 {
	s.wb.mu.Lock()
	defer s.wb.mu.Unlock()
	return s.wb.pending[wbKey{true, id}].lastSeen
}

func (s *Store) sessionsStableStamp() uint64 { return s.readStamp(sessionStableColumns) }
