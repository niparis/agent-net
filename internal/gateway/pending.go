package gateway

import (
	"strings"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// pendingScopeMax is the longest agent list for which applyPending narrows
// its query to the requests of those agents.
var pendingScopeMax = 32

// pendingTables are the tables applyPending reads. Keep it equal to the query
// there (see readThrough).
var pendingTables = []string{"messages", "sessions"}

// applyPending derives current waits from retained messages. Activity clears
// the sender's wait, but does not discharge the recipient's obligation to reply.
// Deriving this on read also clears stale waits retained by older versions.
func (s *Store) applyPending(agents []protocol.AgentView) error {
	// A request touches the view only when its sender or recipient is in the
	// list. For a short list the query keeps just those requests, so the
	// reply checks below are not run for the others.
	scope, args := ``, []any{s.now().Add(-24 * time.Hour).UnixNano(), s.now().UnixNano()}
	if len(agents) > 0 && len(agents) <= pendingScopeMax {
		marks := strings.TrimSuffix(strings.Repeat("?,", len(agents)), ",")
		scope = ` AND (m.sender IN (` + marks + `) OR m.recipient IN (` + marks + `))`
		for i := 0; i < 2; i++ {
			for _, a := range agents {
				args = append(args, a.SessionID)
			}
		}
	}
	rows, err := s.db.Query(pendingQuery(scope), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	byID := make(map[string]int, len(agents))
	for i := range agents {
		byID[agents[i].SessionID] = i
	}
	for rows.Next() {
		var id, from, to, fromName, toName string
		var at int64
		var waiting bool
		if err := rows.Scan(&id, &from, &to, &at, &fromName, &toName, &waiting); err != nil {
			return err
		}
		if i, ok := byID[from]; ok && waiting {
			agents[i].Pending = append(agents[i].Pending, protocol.PendingRequest{MessageID: id, PeerID: to, PeerName: toName, Since: at / int64(time.Second), Outgoing: true})
		}
		if i, ok := byID[to]; ok {
			agents[i].Pending = append(agents[i].Pending, protocol.PendingRequest{MessageID: id, PeerID: from, PeerName: fromName, Since: at / int64(time.Second)})
		}
	}
	return rows.Err()
}

func pendingQuery(scope string) string {
	return `SELECT m.id, m.sender, m.recipient, m.created_at,
 COALESCE(NULLIF(ss.name,''), m.sender), COALESCE(NULLIF(rs.name,''), m.recipient),
 MAX(ss.last_active, ss.harness_activity) <= m.created_at
 AND NOT EXISTS (SELECT 1 FROM messages sent WHERE sent.sender=m.sender AND sent.rowid>m.rowid)
 FROM messages m JOIN sessions ss ON ss.id=m.sender
 JOIN sessions rs ON rs.id=m.recipient
 WHERE m.type='request' AND m.batch_json='' AND m.created_at >= ? AND m.expires_at > ?` + scope + `
 AND m.state IN ('stored','dispatched','delivered','failed','held','held_by_session')
 AND ss.status<>'ended' AND ss.archived_at=0 AND rs.status<>'ended' AND rs.archived_at=0
 AND NOT EXISTS (SELECT 1 FROM messages reply WHERE reply.type IN ` + answeredTypesSQL + ` AND reply.rowid>m.rowid
 AND (reply.conversation_id=m.conversation_id OR (reply.sender=m.recipient AND reply.recipient=m.sender)))
 ORDER BY m.created_at, m.id`
}

type pendingEpisode struct {
	since      time.Time
	lastActive int64
	counted    bool
}

// samplePendingStalls counts each observed idle period once. It deliberately
// starts the clock at first observation, since idle start is not stored.
func (s *Store) samplePendingStalls() error {
	agents, err := s.Agents(protocol.QueryAgents{OnlineOnly: true})
	if err != nil {
		return err
	}
	now := s.now()
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	if s.pendingEpisodes == nil {
		s.pendingEpisodes = make(map[string]pendingEpisode)
	}
	seen := make(map[string]bool)
	for _, a := range agents {
		if a.Status != "idle" || len(a.Pending) == 0 {
			continue
		}
		seen[a.SessionID] = true
		e, ok := s.pendingEpisodes[a.SessionID]
		if !ok || e.lastActive != a.LastActive {
			e = pendingEpisode{since: now, lastActive: a.LastActive}
		}
		if !e.counted && now.Sub(e.since) > 20*time.Minute {
			e.counted = true
			s.pendingStalls++
		}
		s.pendingEpisodes[a.SessionID] = e
	}
	for id := range s.pendingEpisodes {
		if !seen[id] {
			delete(s.pendingEpisodes, id)
		}
	}
	return nil
}
