package tui

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/niparis/agent-net/internal/protocol"
)

func TestDirectPeerScreenProof(t *testing.T) {
	path := os.Getenv("AGENT_NET_DIRECT_PROOF_MESSAGE")
	if path == "" {
		t.Skip("proof input not requested")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var msg protocol.Message
	if err := json.Unmarshal(data, &msg); err != nil {
		t.Fatal(err)
	}
	m := newModel(120, 34)
	m.tab, m.focus, m.messageSubtab = messagesTab, focusFeed, messageAgents
	m.snap.Agents = []protocol.AgentView{agent(msg.From, "n1", "fixture", "claude", "alice", nil), agent(msg.To, "n1", "fixture", "claude", "bob", nil)}
	threadFeed(&m, ev(1, -time.Minute, "msg.stored", msg.ID, msg.From, msg.To, msg.Type, func(e *protocol.FeedEvent) { e.ConversationID = msg.ConversationID }))
	m.feed.byMsg[msg.ID].Body, m.feed.byMsg[msg.ID].Snippet = msg.Body, msg.Body
	m.rebuildConversations()
	frame := ansi.Strip(m.testView())
	for _, want := range []string{"alice", "bob", msg.Body} {
		if !strings.Contains(frame, want) {
			t.Fatalf("missing %q:\n%s", want, frame)
		}
	}
	writeProofFrame(t, "direct-peer", 120, 34, "recipient", "open Messages after the gateway delivers Alice's request to Bob", "the request names Alice and Bob and shows the original body", frame)
}
