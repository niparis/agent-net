package gateway

import (
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// The sender's daemon picks a prompt message's ID, so the gateway takes only
// the shape of one of its own.
func TestPromptMessageRefusesAnIDOfAnotherShape(t *testing.T) {
	s, _ := newTestStore(t)
	a, b := twoSessions(t, s)
	for _, id := range []string{"c_0123456789abcdef", "m_short", "m_0123456789abcdef "} {
		_, _, err := s.StoreMessage(protocol.MsgSend{Sender: a, Recipient: b, Body: "in the prompt", PromptID: id})
		if err == nil || !strings.Contains(err.Error(), "is not a message id") {
			t.Fatalf("prompt_id %q: %v", id, err)
		}
	}
}
