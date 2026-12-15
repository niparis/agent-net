package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/niparis/agent-net/internal/guidance"
	"github.com/niparis/agent-net/internal/protocol"
)

// A delivered message no longer carries a receiver merge authority, and the cut
// merge and deploy settings refuse writes, through the shared settings path and
// through the node setting path.
func TestDeliveryCarriesNoMergeAuthority(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	ids, node := graphSessions(t, s, "sender", "receiver")
	if err := s.SetEdge(protocol.Edge{From: "sender", To: "receiver", Kind: "depends"}, "owner"); err != nil {
		t.Fatal(err)
	}
	connections := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		connections <- ws
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.CloseNow()
	ws := <-connections
	defer ws.CloseNow()
	g := &Gateway{store: s, conns: map[string]*nodeConn{node: {id: node, ws: ws}}}
	msg, _, err := send(s, ids["sender"], ids["receiver"], "hello", "")
	if err != nil {
		t.Fatal(err)
	}
	g.sendDeliver(ctx, node, msg)
	_, raw, err := client.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var frame protocol.MsgDeliver
	if err := json.Unmarshal(raw, &frame); err != nil {
		t.Fatal(err)
	}
	m := frame.Message
	if m.RecipientTrust {
		t.Fatalf("an untrusted receiver got peer trust: %+v", m)
	}
	graph, err := s.Graph()
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Join([]string{
		protocol.AuthorityNote(m.RecipientTrust, m.FromWorker),
		m.RecipientRelation, protocol.NodeContext(graph, "receiver"),
		guidance.Block(guidance.Other),
	}, "\n")
	if strings.Contains(text, "merge and push to the default branch") {
		t.Fatalf("delivered text names a merge rule: %s", text)
	}
	for _, key := range []string{"delivery.merge_authority", "delivery.merge_text_ask", "delivery.deploy_rule"} {
		if _, err := s.WriteSettings([]SettingsChange{{Key: key, Level: "network", Scope: "network", Value: json.RawMessage(`"ask"`)}}, "owner", "test"); err == nil {
			t.Errorf("a cut merge setting accepted a write: %s", key)
		}
	}
	if err := s.SetNodeSetting("receiver", "merge_authority", "ask", "owner"); err == nil {
		t.Fatal("a node merge authority override was accepted")
	}
}
