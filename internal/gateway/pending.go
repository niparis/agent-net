package gateway

import (
	"context"
	"strings"
	"time"

	storedb "github.com/niparis/agent-net/internal/db"
	dbmessages "github.com/niparis/agent-net/internal/db/messages"
	"github.com/niparis/agent-net/internal/protocol"
)

// pendingScopeMax is the longest agent list for which applyPending narrows
// its query to the requests of those agents.
var pendingScopeMax = 32

// pendingTables are the tables applyPending reads. Keep it equal to the query
// there.
var pendingTables = []string{"messages", "sessions"}

// applyPending derives current waits from retained messages. Activity clears
// the sender's wait, but does not discharge the recipient's obligation to reply.
// Deriving this on read also clears stale waits retained by older versions.
func (s *Store) applyPending(agents []protocol.AgentView) error {
	return s.applyPendingCtx(context.Background(), agents)
}

// applyPendingCtx is applyPending inside a read that ctx records.
func (s *Store) applyPendingCtx(ctx context.Context, agents []protocol.AgentView) error {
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
	requests, err := dbmessages.PendingRequests(storedb.ForRead(ctx, s.db), scope, args...)
	if err != nil {
		return err
	}
	byID := make(map[string]int, len(agents))
	for i := range agents {
		byID[agents[i].SessionID] = i
	}
	for _, r := range requests {
		if i, ok := byID[r.From]; ok && r.Waiting {
			agents[i].Pending = append(agents[i].Pending, protocol.PendingRequest{MessageID: r.ID, PeerID: r.To, PeerName: r.ToName, Since: r.At / int64(time.Second), Outgoing: true})
		}
		if i, ok := byID[r.To]; ok {
			agents[i].Pending = append(agents[i].Pending, protocol.PendingRequest{MessageID: r.ID, PeerID: r.From, PeerName: r.FromName, Since: r.At / int64(time.Second)})
		}
	}
	return nil
}

// pendingQuery derives the open requests of the agents, over an optional agent
// scope. The text is built at run time in the messages domain.
func pendingQuery(scope string) string { return dbmessages.PendingQuery(scope) }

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
