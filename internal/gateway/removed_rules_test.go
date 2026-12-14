package gateway

import (
	"strconv"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// The gateway keeps no inbox cap, no CTO ask rate and no queue receipt. Each
// of these was a rule of its own; this test holds the plain path they left.
func TestRemovedRulesLeaveNoTrace(t *testing.T) {
	t.Parallel()
	t.Run("no inbox limit", func(t *testing.T) {
		t.Parallel()
		s, _ := newTestStore(t)
		a, b := twoSessions(t, s)
		for i := 0; i < 6; i++ {
			if _, _, err := s.StoreMessage(protocol.MsgSend{Sender: a, Recipient: b, Type: protocol.TypeNotification,
				Body: "w", IdempotencyKey: "w-" + strconv.Itoa(i)}); err != nil {
				t.Fatalf("message %d: %v", i+1, err)
			}
		}
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM messages WHERE recipient=?`, b).Scan(&n); err != nil || n != 6 {
			t.Fatalf("stored %d of 6, err=%v", n, err)
		}
	})
	t.Run("no cto ask rate", func(t *testing.T) {
		t.Parallel()
		s, _, cto, lead, _ := ctoLeadFixture(t)
		putInRepo(t, s, lead, "lead-agent", "demo")
		for i := 0; i < 4; i++ {
			m, _, note, err := s.StoreLeadMessage(protocol.MsgSend{Sender: lead, Recipient: cto, Body: "question", Type: protocol.TypeRequest})
			if err != nil || m.State != protocol.StateStored || strings.Contains(note, "held") {
				t.Fatalf("request %d: %+v %q %v", i+1, m, note, err)
			}
		}
	})
}
