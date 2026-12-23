package gateway

import (
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// A plain member starts a new message to the CTO and to another Repo's lead.
// The CTO takes it as a request or a notification, and a reply still works.
func TestAnySessionStartsMessageToCTOAndAnotherLead(t *testing.T) {
	t.Parallel()
	s, _, cto, alice, bob := ctoLeadFixture(t)
	putInRepo(t, s, alice, "lead-agent", "demo")
	putInRepo(t, s, bob, "other-lead-agent", "other")
	var node string
	if err := s.db.QueryRow(`SELECT node_id FROM sessions WHERE id=?`, alice).Scan(&node); err != nil {
		t.Fatal(err)
	}
	carol, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "carol", Repo: protocol.RepoInfo{Project: "demo"}})
	if err != nil {
		t.Fatal(err)
	}
	putInRepo(t, s, carol, "member-agent", "demo")

	for name, send := range map[string]protocol.MsgSend{
		"request to the CTO":      {Sender: carol, Recipient: cto, Body: "may I use your tool?", Type: protocol.TypeRequest},
		"notification to the CTO": {Sender: carol, Recipient: cto, Body: "just so you know", Type: protocol.TypeNotification},
		"request to another lead": {Sender: carol, Recipient: bob, Body: "hello other lead", Type: protocol.TypeRequest},
	} {
		m, _, err := s.StoreMessage(send)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if m.State != protocol.StateStored {
			t.Errorf("%s: state = %s, want stored", name, m.State)
		}
	}

	root, _, err := s.StoreMessage(protocol.MsgSend{Sender: cto, Recipient: carol, Body: "question", Type: protocol.TypeRequest, FromCTO: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.StoreMessage(protocol.MsgSend{Sender: carol, Recipient: cto, Body: "answer", ParentID: root.ID}); err != nil {
		t.Fatalf("reply to the CTO: %v", err)
	}
}
