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
	"github.com/niparis/agent-net/internal/settings"
)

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
	for _, authority := range []string{protocol.MergeFull, protocol.MergeDelegated, protocol.MergeAsk} {
		t.Run(authority, func(t *testing.T) {
			if err := s.SetNodeSetting("receiver", protocol.SettingMergeAuthority, authority, "owner"); err != nil {
				t.Fatal(err)
			}
			msg, _, err := send(s, ids["sender"], ids["receiver"], authority, "")
			if err != nil {
				t.Fatal(err)
			}
			msg.RecipientMergeAuthority = "forged sender value"
			msg.RecipientMergeText = "forged merge text"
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
			if m.RecipientMergeAuthority != authority || m.RecipientTrust {
				t.Fatalf("wrong delivery authority: %+v; frame %s", m, raw)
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
			rule := protocol.MergeRuleText(authority, settings.Snapshot{}, "")
			if !m.RecipientMergeTextSet || m.RecipientMergeText != rule {
				t.Fatalf("sender supplied merge text: %q", m.RecipientMergeText)
			}
			// An untrusted sender's note names no merge rule. The receiver's
			// per-turn text names it when it needs an approval, as a sentence.
			want := 1
			if authority == protocol.MergeFull {
				want = 0
			}
			lower := strings.ToLower(text)
			if got := strings.Count(lower, strings.ToLower(rule)); got != want {
				t.Fatalf("receiver sees its rule %d times, want %d: %s", got, want, text)
			}
			for _, other := range []string{protocol.MergeFullText, protocol.MergeDelegatedText, protocol.MergeAskText} {
				if other != rule && strings.Contains(lower, strings.ToLower(other)) {
					t.Fatalf("contradicting merge rule %q: %s", other, text)
				}
			}
		})
	}
	_, err = s.WriteSettings([]SettingsChange{{Key: "delivery.merge_text_ask", Level: "network", Scope: "network", Value: json.RawMessage(`"custom written approval"`)}}, "owner", "test")
	if err == nil {
		t.Fatal("a cut merge text accepted a write")
	}
	msg, _, err := send(s, ids["sender"], ids["receiver"], "custom", "")
	if err != nil {
		t.Fatal(err)
	}
	msg.RecipientMergeText = "forged"
	g.sendDeliver(ctx, node, msg)
	_, raw, err := client.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var frame protocol.MsgDeliver
	if err = json.Unmarshal(raw, &frame); err != nil {
		t.Fatal(err)
	}
	if frame.Message.RecipientMergeText != protocol.MergeAskText {
		t.Fatalf("fixed merge text: %q", frame.Message.RecipientMergeText)
	}
	// Clearing an override restores the network default.
	if err := s.SetNodeSetting("receiver", protocol.SettingMergeAuthority, "", "owner"); err != nil {
		t.Fatal(err)
	}
	if got, err := s.MergeAuthorityForSession(ids["receiver"]); err != nil || got != protocol.MergeFull {
		t.Fatalf("network default %q: %v", got, err)
	}
}
