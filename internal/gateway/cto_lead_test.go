package gateway

import (
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// ctoLeadFixture is a store with two agent sessions and a registered CTO.
func ctoLeadFixture(t *testing.T) (*Store, *clock, string, string, string) {
	t.Helper()
	s, c := newTestStore(t)
	node, alice, bob := conversationFixture(t, s)
	if _, err := s.db.Exec(`INSERT OR REPLACE INTO gateway_state(key,value,updated_at) VALUES('graph_ref_gate','1',0)`); err != nil {
		t.Fatal(err)
	}
	if err := s.loadGraphRefs(); err != nil {
		t.Fatal(err)
	}
	cto, err := s.RegisterCTOSession(node)
	if err != nil {
		t.Fatal(err)
	}
	return s, c, cto, alice, bob
}

// setAgentFor gives a session a lasting Agent. The agent row is created when
// the test did not make one already.
func setAgentFor(t *testing.T, s *Store, session, agent string) {
	t.Helper()
	if _, err := s.db.Exec(`INSERT OR IGNORE INTO agents(id,display_name,role,created_at,updated_at,tombstone) VALUES(?,?,?,0,0,0)`, agent, agent, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE sessions SET agent_id=? WHERE id=?`, agent, session); err != nil {
		t.Fatal(err)
	}
}

// putInRepo places a session of agent in repo. The first Agent put in a repo
// leads it, with this session as its lead session.
func putInRepo(t *testing.T, s *Store, session, agent, repo string) {
	t.Helper()
	setAgentFor(t, s, session, agent)
	mustExec(t, s, `INSERT OR IGNORE INTO repos(id,display_name,created_at,updated_at,lead_agent_id) VALUES(?,?,0,0,?)`, repo, repo, agent)
	mustExec(t, s, `UPDATE sessions SET repo_id=? WHERE id=?`, repo, session)
	mustExec(t, s, `UPDATE agents SET lead_session=? WHERE id=? AND id IN (SELECT lead_agent_id FROM repos WHERE id=?)`, session, agent, repo)
}

// A Repo's lead reports to the CTO (decision 0205), so it may start a request
// with it.
func TestCTORepoLeadRequestAllowed(t *testing.T) {
	t.Parallel()
	s, _, cto, alice, _ := ctoLeadFixture(t)
	putInRepo(t, s, alice, "lead-agent", "demo")

	m, _, err := s.StoreMessage(protocol.MsgSend{Sender: alice, Recipient: cto, Body: "May I use your tool?", Type: protocol.TypeRequest})
	if err != nil {
		t.Fatalf("repo lead request refused: %v", err)
	}
	if m.State != protocol.StateStored {
		t.Fatalf("state = %s, want stored", m.State)
	}
}

func TestCTORepoLeadNotificationAllowed(t *testing.T) {
	t.Parallel()
	s, _, cto, alice, _ := ctoLeadFixture(t)
	putInRepo(t, s, alice, "lead-agent", "demo")

	m, _, err := s.StoreMessage(protocol.MsgSend{Sender: alice, Recipient: cto, Body: "just so you know", Type: protocol.TypeNotification})
	if err != nil {
		t.Fatalf("notification from a repo lead: %v", err)
	}
	if m.State != protocol.StateStored {
		t.Fatalf("state = %s, want stored", m.State)
	}
}

// A member may also start a request with the CTO (decision 0243).
func TestCTOMemberRequestAllowed(t *testing.T) {
	t.Parallel()
	s, _, cto, alice, bob := ctoLeadFixture(t)
	putInRepo(t, s, alice, "lead-agent", "demo")
	putInRepo(t, s, bob, "member-agent", "demo")

	m, _, err := s.StoreMessage(protocol.MsgSend{Sender: bob, Recipient: cto, Body: "hello", Type: protocol.TypeRequest})
	if err != nil {
		t.Fatalf("member request: %v", err)
	}
	if m.State != protocol.StateStored {
		t.Fatalf("state = %s, want stored", m.State)
	}
}

// An Agent has no lead level of its own any more: lead_set on an Agent is
// refused with the way to change a lead.
func TestLeadSetOnAnAgentRefused(t *testing.T) {
	t.Parallel()
	s, _, _, alice, _ := ctoLeadFixture(t)
	setAgentFor(t, s, alice, "lead-agent")
	ref := protocol.GraphRef{Kind: "agent", ID: "lead-agent"}
	err := s.SetLead(protocol.LeadSetRequest{Ref: ref, Lead: &ref}, "owner", false)
	if err == nil || !strings.Contains(err.Error(), "lead_set ref repo") {
		t.Fatalf("lead_set on an Agent: %v", err)
	}
}

// Any session may send the CTO a request or a notification, including a
// session's worker and one marked as a worker notice.
func TestAnySessionSendsTheCTOANewMessage(t *testing.T) {
	t.Parallel()
	s, _, cto, alice, bob := ctoLeadFixture(t)
	putInRepo(t, s, alice, "lead-agent", "demo")
	mustExec(t, s, `UPDATE sessions SET worker=json_object('owner',?) WHERE id=?`, alice, bob)

	if _, _, err := s.StoreMessage(protocol.MsgSend{Sender: bob, Recipient: cto, Body: "unasked", WorkerNotice: true}); err != nil {
		t.Fatalf("a worker's message to the CTO: %v", err)
	}
	if _, _, err := s.StoreMessage(protocol.MsgSend{Sender: alice, Recipient: cto, Body: "from my session", Type: protocol.TypeNotification, WorkerNotice: true}); err != nil {
		t.Fatalf("a notice to the CTO: %v", err)
	}
}
