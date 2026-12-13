package gateway

import (
	"context"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// The pre-0165 CTO classification frames are gone. The two actors the TUI CTO
// box used are refused like any unknown actor, and old history rows still show.
func TestCTOFramesAndOldActorsAreGone(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	_, node := graphSessions(t, s, "cogforge")
	g := &Gateway{store: s}
	nc := &nodeConn{id: node}
	for _, frame := range []string{"cto.graph_class", "cto.capabilities"} {
		if _, err := g.handle(context.Background(), nc, frame, []byte(`{}`)); err == nil || !strings.Contains(err.Error(), "unknown frame type") {
			t.Errorf("%s: %v", frame, err)
		}
	}
	for _, actor := range []string{"cto", protocol.CTOOwnerWordsActor} {
		if err := s.SetCharter("cogforge", "purpose", "written by "+actor, actor); err != nil {
			t.Errorf("%s write: %v", actor, err)
		}
	}
	for _, actor := range []string{"CTO (minor)", "CTO (owner window)"} {
		if err := s.SetCharter("cogforge", "purpose", "old actor", actor); err == nil {
			t.Errorf("%s write was allowed", actor)
		}
	}
	if _, err := s.db.Exec(`INSERT INTO graph_history(type,node,attr,old_value,new_value,at,actor,target_kind) VALUES('charter','cogforge','purpose','','legacy minor row',0,'CTO (minor)','repo')`); err != nil {
		t.Fatal(err)
	}
	h, err := s.CTOGraphHistory(0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range h {
		if c.NewValue == "legacy minor row" {
			found = true
		}
	}
	if !found {
		t.Fatalf("old CTO (minor) row missing from history: %+v", h)
	}
}

// ctoGraphFixture is a store with two projects and a registered CTO session.
func ctoGraphFixture(t *testing.T) (*Store, map[string]string, string, string) {
	t.Helper()
	s, _ := newTestStore(t)
	ids, node := graphSessions(t, s, "cogforge", "tenebrae")
	cto, err := s.RegisterCTOSession(node)
	if err != nil {
		t.Fatal(err)
	}
	return s, ids, node, cto
}

func TestGraphViewHasTheFixedCTONode(t *testing.T) {
	t.Parallel()
	s, _, _, _ := ctoGraphFixture(t)
	view, err := s.GraphView("", protocol.GraphHistoryPerNode)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, n := range view.Nodes {
		if n.Name == protocol.CTONodeName {
			found = true
			if n.Kind != "cto" {
				t.Fatalf("CTO kind %q, want cto", n.Kind)
			}
			if n.Charter != (protocol.Charter{}) {
				t.Fatalf("the CTO node has a charter: %+v", n.Charter)
			}
			if n.SessionCount != 1 || len(n.Sessions) != 1 {
				t.Fatalf("the CTO session is not on its node: %+v", n)
			}
		}
	}
	if !found {
		t.Fatalf("no CTO node in %+v", view.Nodes)
	}
}

func TestGraphEdgeToCTOCarriesItsRequestRule(t *testing.T) {
	t.Parallel()
	s, ids, _, cto := ctoGraphFixture(t)
	if err := s.SetEdge(protocol.Edge{From: "cogforge", To: protocol.CTONodeName, Kind: "depends", Rule: "ask"}, "owner"); err != nil {
		t.Fatal(err)
	}
	rule, err := s.RequestRule(ids["cogforge"], cto)
	if err != nil || rule != "ask" {
		t.Fatalf("request rule from cogforge to the CTO = %q, %v", rule, err)
	}
	if rule, err := s.RequestRule(ids["tenebrae"], cto); err != nil || rule != "normal" {
		t.Fatalf("request rule from an unconfigured project = %q, %v", rule, err)
	}
	view, err := s.GraphView("cogforge", protocol.GraphHistoryPerNode)
	if err != nil {
		t.Fatal(err)
	}
	var edge *protocol.Edge
	for i := range view.Edges {
		if view.Edges[i].To == protocol.CTONodeName {
			edge = &view.Edges[i]
		}
	}
	if edge == nil || edge.Rule != "ask" {
		t.Fatalf("graph view lacks the rule edge: %+v", view.Edges)
	}
}

func TestFeedEventCarriesOwnerApprovalOfACTOSend(t *testing.T) {
	t.Parallel()
	s, ids, _, cto := ctoGraphFixture(t)
	if _, _, err := s.StoreMessage(protocol.MsgSend{Sender: cto, Recipient: ids["cogforge"], Type: protocol.TypeRequest,
		Body: "the owner's words", FromCTO: true, OwnerApproved: true}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.StoreMessage(protocol.MsgSend{Sender: cto, Recipient: ids["tenebrae"], Type: protocol.TypeRequest,
		Body: "a peer request"}); err != nil {
		t.Fatal(err)
	}
	events, err := s.FeedEvents(0, 20)
	if err != nil {
		t.Fatal(err)
	}
	var approved, plain bool
	for _, e := range events {
		if e.Kind != "msg.stored" {
			continue
		}
		switch e.To {
		case ids["cogforge"]:
			approved = e.FromCTO && e.OwnerApproved
			if e.Voice {
				t.Fatal("a CTO message is voice even without owner approval")
			}
		case ids["tenebrae"]:
			plain = !e.OwnerApproved && !e.Voice
		}
	}
	if !approved || !plain {
		t.Fatalf("owner approval not carried: approved=%v plain=%v events=%+v", approved, plain, events)
	}
}
