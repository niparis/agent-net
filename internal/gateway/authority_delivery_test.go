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

// The gateway computes the receiver's merge authority and rule text itself, so
// a sender cannot forge them. Merge no longer has an approval gate, so the
// receiver's rule is always full and its turns name no merge rule.
func TestDeliveryUsesReceiverMergeAuthority(t *testing.T) {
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
	msg, _, err := send(s, ids["sender"], ids["receiver"], "forged", "")
	if err != nil {
		t.Fatal(err)
	}
	msg.RecipientMergeAuthority = protocol.MergeAsk
	msg.RecipientMergeText = "forged merge text"
	msg.RecipientMergeTextSet = false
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
	if m.RecipientMergeAuthority != protocol.MergeFull || m.RecipientTrust {
		t.Fatalf("wrong delivery authority: %+v; frame %s", m, raw)
	}
	if !m.RecipientMergeTextSet || m.RecipientMergeText != protocol.MergeFullText {
		t.Fatalf("sender supplied merge text: %q set=%v", m.RecipientMergeText, m.RecipientMergeTextSet)
	}
	graph, err := s.Graph()
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Join([]string{
		protocol.AuthorityNote(m.RecipientTrust, m.FromWorker, m.RecipientMergeAuthority),
		m.RecipientRelation, protocol.NodeContext(graph, "receiver"),
		guidance.Block(guidance.Other),
	}, "\n")
	// An untrusted sender's note names no merge rule, and with no gate the
	// receiver's turn names none either.
	for _, rule := range []string{protocol.MergeFullText, protocol.MergeDelegatedText, protocol.MergeAskText} {
		if strings.Contains(strings.ToLower(text), strings.ToLower(rule)) {
			t.Fatalf("delivered text names merge rule %q: %s", rule, text)
		}
	}
	// The cut merge settings refuse writes, through the shared settings path
	// and through the node setting path.
	for _, key := range []string{"delivery.merge_authority", "delivery.merge_text_ask"} {
		if _, err := s.WriteSettings([]SettingsChange{{Key: key, Level: "network", Scope: "network", Value: json.RawMessage(`"ask"`)}}, "owner", "test"); err == nil {
			t.Errorf("a cut merge setting accepted a write: %s", key)
		}
	}
	if err := s.SetNodeSetting("receiver", protocol.SettingMergeAuthority, protocol.MergeAsk, "owner"); err == nil {
		t.Fatal("a node merge authority override was accepted")
	}
	if got, err := s.MergeAuthorityForSession(ids["receiver"]); err != nil || got != protocol.MergeFull {
		t.Fatalf("network default %q: %v", got, err)
	}
}
