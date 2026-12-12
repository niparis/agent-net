package gateway

import (
	"context"
	"encoding/json"
	"github.com/niparis/agent-net/internal/protocol"
	"testing"
)

func TestCTONetworkSession(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	agent, peer := twoSessions(t, s)
	node := mustNode(t, s, agent)
	if err := s.SetCTOTitle("Atlas", "owner"); err != nil {
		t.Fatal(err)
	}
	id, err := s.RegisterCTOSession(node)
	if err != nil {
		t.Fatal(err)
	}
	again, err := s.RegisterCTOSession(node)
	if err != nil || again != id {
		t.Fatalf("unstable ID: %s %s %v", id, again, err)
	}
	a, ok, err := s.Agent(id)
	if err != nil || !ok || a.Profile.Name != "CTO" || a.Harness != "cto" {
		t.Fatalf("directory: %+v %v", a, err)
	}
	owner, err := s.UpsertSession(node, protocol.SessionInfo{Harness: protocol.OwnerHarness, NativeID: protocol.OwnerNativeID})
	if err != nil {
		t.Fatal(err)
	}
	for _, sender := range []string{agent, peer, owner} {
		if _, _, err := s.StoreMessage(protocol.MsgSend{Sender: sender, Recipient: peer, Body: "forged", FromCTO: true}); err == nil {
			t.Fatal("accepted other session flag")
		}
	}
	if _, _, err := s.StoreMessage(protocol.MsgSend{Sender: id, Recipient: peer, Body: "approved", FromCTO: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RenameSession(id, "custom"); err == nil {
		t.Fatal("renamed CTO")
	}
	if _, err := s.RenameSession(agent, "CTO"); err == nil {
		t.Fatal("claimed reserved name")
	}
	if _, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "cto", NativeID: "forged"}); err == nil {
		t.Fatal("forged registration")
	}
	if _, err := s.SyncSessions(node, nil); err != nil {
		t.Fatal(err)
	}
	a, _, _ = s.Agent(id)
	if !a.Online {
		t.Fatal("sync removed CTO")
	}
}

func TestCTORegistrationRequiresOwnerAuthority(t *testing.T) {
	g, node := mcpGateway(t)
	owner, err := g.store.UpsertSession(node, protocol.SessionInfo{Harness: protocol.OwnerHarness, NativeID: protocol.OwnerNativeID})
	if err != nil {
		t.Fatal(err)
	}
	agent, err := g.store.UpsertSession(node, protocol.SessionInfo{Harness: "pi", NativeID: "agent"})
	if err != nil {
		t.Fatal(err)
	}
	for _, caller := range []string{"", agent} {
		raw, _ := json.Marshal(map[string]string{"owner": caller})
		if _, err := g.handle(context.Background(), &nodeConn{id: node}, "cto.session.register", raw); err == nil {
			t.Fatalf("accepted caller %q", caller)
		}
	}
	raw, _ := json.Marshal(map[string]string{"owner": owner})
	if _, err := g.handle(context.Background(), &nodeConn{id: node}, "cto.session.register", raw); err != nil {
		t.Fatal(err)
	}
	other, _, err := g.store.CreateNode("other", "linux")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.handle(context.Background(), &nodeConn{id: other}, "cto.session.register", raw); err == nil {
		t.Fatal("accepted another node's owner")
	}
}

func TestCTOSessionMovesWithoutChangingIdentity(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	agent, peer := twoSessions(t, s)
	node := mustNode(t, s, agent)
	id, err := s.RegisterCTOSession(node)
	if err != nil {
		t.Fatal(err)
	}
	m, _, err := s.StoreMessage(protocol.MsgSend{Sender: id, Recipient: peer, Body: "before move"})
	if err != nil {
		t.Fatal(err)
	}
	other := mustNode(t, s, peer)
	if other == node {
		t.Fatal("fixture needs different nodes")
	}
	moved, err := s.RegisterCTOSession(other)
	if err != nil || moved != id {
		t.Fatalf("move: %s %v", moved, err)
	}
	a, _, err := s.Agent(id)
	if err != nil || a.NodeID != other || a.Profile.Name != "CTO" {
		t.Fatalf("moved directory: %+v %v", a, err)
	}
	saved, ok, err := s.Message(m.ID)
	if err != nil || !ok || saved.From != moved {
		t.Fatalf("lost conversation: %+v %v", saved, err)
	}
}

// The 30 day redirect of replies to old owner-session CTO conversations is
// gone: a reply goes back to the sender of its parent, even when that sender
// was the owner session and the message is marked as sent by the CTO.
func TestReplyToOwnerSessionCTORootStaysWithOwner(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	agent, peer := twoSessions(t, s)
	node := mustNode(t, s, agent)
	owner, err := s.UpsertSession(node, protocol.SessionInfo{Harness: protocol.OwnerHarness, NativeID: protocol.OwnerNativeID})
	if err != nil {
		t.Fatal(err)
	}
	root, _, err := s.StoreMessage(protocol.MsgSend{Sender: owner, Recipient: peer, Body: "old CTO conversation"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec(`UPDATE messages SET sender_cto=1 WHERE id=?`, root.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.RegisterCTOSession(node); err != nil {
		t.Fatal(err)
	}
	reply, _, err := s.StoreMessage(protocol.MsgSend{Sender: peer, Recipient: owner, ParentID: root.ID, Body: "answer"})
	if err != nil || reply.To != owner {
		t.Fatalf("reply: %+v %v", reply, err)
	}
}

// A network is new only while no CTO, chief or merger exists. Setup reads it
// to decide whether it may write role lists and start roles.
func TestRoleNetworkIsNewUntilARoleExists(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	agent, _ := twoSessions(t, s)
	got, err := s.RoleNetwork()
	if err != nil || !got.New() {
		t.Fatalf("empty network = %+v, %v", got, err)
	}
	if _, err := s.RegisterCTOSession(mustNode(t, s, agent)); err != nil {
		t.Fatal(err)
	}
	if got, err = s.RoleNetwork(); err != nil || got.New() || got.CTOSession == "" {
		t.Fatalf("network with a CTO = %+v, %v", got, err)
	}
}
