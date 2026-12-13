package gateway

import (
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// roleSenders makes a store with a registered CTO and an owner session, the one
// sender the CTO takes a new message from.
func roleSenders(t *testing.T) (s *Store, node, cto, owner string) {
	t.Helper()
	s, _ = newTestStore(t)
	owner, other := twoSessions(t, s)
	if err := s.db.QueryRow(`SELECT node_id FROM sessions WHERE id=?`, other).Scan(&node); err != nil {
		t.Fatal(err)
	}
	mustExec(t, s, `UPDATE sessions SET harness=? WHERE id=?`, protocol.OwnerHarness, owner)
	return s, node, ctoSession(t, s, node), owner
}

// The CTO role address follows the registered CTO network session, and the
// sender is told which session got it.
func TestRoleAddressFollowsCTOSession(t *testing.T) {
	t.Parallel()
	s, _, cto, owner := roleSenders(t)
	m, _, note, err := s.StoreLeadMessage(protocol.MsgSend{Sender: owner, Recipient: "cto", Body: "a message for the CTO"})
	if err != nil {
		t.Fatal(err)
	}
	if m.To != cto || !strings.Contains(note, cto) {
		t.Fatalf("message to the cto role went to %s with note %q, want the CTO session %s", m.To, note, cto)
	}
}

// "chief" is an ordinary name now: with no session of that name it reaches
// nobody.
func TestChiefIsNoRoleAddress(t *testing.T) {
	t.Parallel()
	s, node, _, owner := roleSenders(t)
	if _, _, err := s.StoreMessage(protocol.MsgSend{Sender: owner, Recipient: "chief", Body: "anyone there?"}); err == nil {
		t.Fatal("a message to \"chief\" found a session")
	}
	named, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "named", Name: "chief"})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, s, `UPDATE sessions SET online=1 WHERE id=?`, named)
	if got, err := s.ResolveLeadAddress("chief"); err != nil || got != named {
		t.Fatalf("lookup of chief = %s, %v; want the session of that name %s", got, err, named)
	}
}

// The name lookup resolves a role address before any session name, so a
// session called "cto" does not shadow the CTO. agent_message_send resolves its
// address through this lookup.
func TestRoleAddressNameLookupPrefersTheRole(t *testing.T) {
	t.Parallel()
	s, node, cto, _ := roleSenders(t)
	decoy, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "claude", NativeID: "cto-decoy", Name: "cto"})
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, s, `UPDATE sessions SET online=1 WHERE id=?`, decoy)
	if got, err := s.ResolveLeadAddress("cto"); err != nil || got != cto {
		t.Fatalf("lookup of cto = %s, %v; want the CTO session %s", got, err, cto)
	}
}
