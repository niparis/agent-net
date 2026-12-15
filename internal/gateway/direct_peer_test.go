package gateway

import (
	"context"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestPeerRequestReachesAddressedSession(t *testing.T) {
	r := newLeadRig(t)
	m, _, route, err := r.s.StoreLeadMessage(protocol.MsgSend{Sender: r.outsider, Recipient: r.member1, Body: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	if m.To != r.member1 || m.From != r.outsider || m.Body != "hello" || route != "" {
		t.Fatalf("message = %+v, route = %q; want original sender, recipient and body", m, route)
	}
}

func TestBotRequestReachesAddressedMember(t *testing.T) {
	r := newLeadRig(t)
	app, err := r.s.CreateApp("cursor", "bot", "c1", "Cursor", nil)
	if err != nil {
		t.Fatal(err)
	}
	bot, err := r.s.touchBot(app)
	if err != nil {
		t.Fatal(err)
	}
	m, _, route, err := r.s.StoreLeadMessage(protocol.MsgSend{Sender: bot, Recipient: r.member1, Type: protocol.TypeRequest, Body: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	if m.From != bot || m.FromHarness != "bot" || m.To != r.member1 || route != "" {
		t.Fatalf("message = %+v, route = %q; want direct request from bot to member", m, route)
	}
}

func TestPeerRequestIgnoresOldEdgeRule(t *testing.T) {
	for _, rule := range []string{"ask", "never"} {
		t.Run(rule, func(t *testing.T) {
			s, _ := newTestStore(t)
			a, b := twoSessions(t, s)
			if _, err := s.db.Exec(`UPDATE sessions SET repo_project=CASE id WHEN ? THEN 'consumer' ELSE 'provider' END WHERE id IN (?,?)`, a, a, b); err != nil {
				t.Fatal(err)
			}
			if err := s.SetEdge(protocol.Edge{From: "*", To: "provider", Kind: "depends", Rule: rule}, "owner"); err != nil {
				t.Fatal(err)
			}
			m, _, err := send(s, a, b, "request", "")
			if err != nil || m.State != protocol.StateStored {
				t.Fatalf("message = %+v, err = %v", m, err)
			}
		})
	}
}

func TestPeerDeliveryIgnoresOldEdgeRule(t *testing.T) {
	f := newCitedFixture(t)
	if _, err := f.s.db.Exec(`UPDATE sessions SET repo_project=CASE id WHEN ? THEN 'consumer' ELSE 'provider' END WHERE id IN (?,?)`, f.alice, f.alice, f.bob); err != nil {
		t.Fatal(err)
	}
	m := f.store(t, f.alice, f.bob, "hello", "delivery")
	if err := f.s.SetEdge(protocol.Edge{From: "*", To: "provider", Kind: "depends", Rule: "ask"}, "owner"); err != nil {
		t.Fatal(err)
	}
	g := &Gateway{store: f.s}
	if _, _, ready := g.prepareDelivery(context.Background(), f.node, m, false, true); !ready {
		t.Fatal("request was held at delivery")
	}
	got := deliverThroughGateway(t, f, m)
	if got.To != f.bob || got.From != f.alice || got.Body != "hello" {
		t.Fatalf("delivered = %+v", got)
	}
}
