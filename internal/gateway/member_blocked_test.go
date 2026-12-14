package gateway

import (
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

func announce(t *testing.T, s *Store, session string, p protocol.ProfileAnnounce) {
	t.Helper()
	node, err := s.SessionNode(session)
	if err != nil {
		t.Fatal(err)
	}
	p.SessionID = session
	if _, err := s.Announce(node, p); err != nil {
		t.Fatal(err)
	}
}

// leadMemberRig returns a member (the session of repo demo) and its lead: the
// Agent "other" leads the member's Repo, so the member sits under the lead
// session in the Sessions tree (decision 0205).
func leadMemberRig(t *testing.T) (s *Store, c *clock, member, lead string) {
	t.Helper()
	s = typedStore(t)
	if err := s.db.QueryRow(`SELECT id FROM sessions WHERE repo_id='demo'`).Scan(&member); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow(`SELECT id FROM sessions WHERE repo_id='other'`).Scan(&lead); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE repos SET lead_agent_id='other' WHERE id='demo'`); err != nil {
		t.Fatal(err)
	}
	c = &clock{t: time.Date(2026, 11, 9, 0, 10, 0, 0, time.UTC)}
	s.now = c.now
	return s, c, member, lead
}

const deniedMerge = "blocked on the owner: PR #130 is ready, merge was denied in this session"

// When the member works again, nothing is sent. A later block of the same text
// is a new block and tells the lead again.

// runningWorker starts a worker that member owns and that is still running. It
// returns the worker's session id.
func runningWorker(t *testing.T, s *Store, c *clock, member string) string {
	t.Helper()
	node := mustNode(t, s, member)
	id, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "opencode", NativeID: "rework-worker", Name: "rework",
		Status: "idle", LastActive: c.t.Unix(),
		Worker: &protocol.WorkerInfo{ID: "w-rework", Owner: member, StartedAt: c.t.Unix()}})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// finget's announce named its own running worker by session id, under a
// "blocked" answer. The worker's end is the only thing that changes the rule.

// A progress answer that only says it waits on the member's own running worker
// is normal progress, so the lead hears nothing.

// The waits that still reach the lead with a running worker: an explicit
// blocked answer, a wait the member set in the waiting field, and a phrase that
// is not a progress answer.

// A member with no running worker still tells the lead about a phrase match.
