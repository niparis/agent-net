package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// A thread whose history is larger than one reply can be, on the real app
// server: after a restart the daemon adopts it, delivers to it and confirms the
// delivery without losing the link.
func TestRealCodexLongThreadKeepsTheLink(t *testing.T) {
	n, _, codexHome, _, repo := realCodexFirstMessageNode(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	r, err := n.d.sessionStart(ctx, protocol.SessionStartRequest{
		Project: repo, Harness: "codex", NodeID: "Codex-Probe", CTOProposal: true, FirstMessage: "Start the thread.",
	})
	if err != nil || r.Status != "started" {
		t.Fatalf("start: %+v %v", r, err)
	}
	waitCodexRollout(t, codexHome, r.NativeID, func(answers []string, _ string) bool { return len(answers) > 0 })
	done := make(chan struct{}, 100)
	window, err := dialCodexSocket(ctx, codexSocketPath(codexHome), "test", func(method string, _ json.RawMessage) {
		if method == "turn/completed" {
			done <- struct{}{}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer window.close()
	if _, err := window.call(ctx, "thread/resume", map[string]any{"threadId": r.NativeID}); err != nil {
		t.Fatal(err)
	}
	// One turn takes at most about a million characters.
	big := strings.Repeat("x ", 500_000)
	for range 36 {
		if _, err := window.call(ctx, "turn/start", map[string]any{"threadId": r.NativeID,
			"input": []map[string]any{{"type": "text", "text": big, "text_elements": []any{}}}}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatal("no end of a turn")
		}
	}

	n.restart()
	n.d.cfg.testNoDeliveryConfirm, n.d.cfg.deliveryConfirmWait = false, time.Second
	eventually(t, "the thread is a session again", func() bool { return n.d.SessionID("codex", r.NativeID) != "" })
	if !n.d.holdsOwnerCodex(r.NativeID) {
		t.Fatalf("the long thread is not held:\n%s", n.logs.String())
	}
	a := n.d.codexAdapter()
	link := a.client()
	m := protocol.Message{ID: "msg-real-long", Body: "Find this message.", From: "agent-a"}
	info := protocol.SessionInfo{Harness: "codex", NativeID: r.NativeID, SessionID: n.d.SessionID("codex", r.NativeID)}
	if res := a.Deliver(ctx, info, m); !res.Delivered {
		t.Fatalf("delivery: %s", res.Detail)
	}
	eventually(t, "the delivery confirmed", func() bool { return strings.Contains(n.logs.String(), "session.delivery_confirmed msg="+m.ID) })
	if a.client() != link || strings.Contains(n.logs.String(), "session.delivery_check_failed") {
		t.Fatalf("the link did not stay up:\n%s", n.logs.String())
	}
}
