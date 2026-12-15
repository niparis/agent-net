package daemon

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestMessageOwnerWordsAcrossMachines(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	sender := startNode(t, g, nodeOpts{cmdline: "pi"})
	receiver := startNode(t, g, nodeOpts{cmdline: "pi"})
	from, fromID := helloPi(t, sender, "sender", t.TempDir(), true)
	to, toID := helloPi(t, receiver, "receiver", t.TempDir(), true)
	const quote = "please remove the old clips"
	sender.d.rememberOwnerPrompt(fromID, quote)
	if _, err := from.call("send", map[string]any{"to": toID, "body": "Please do this", "owner_words": quote}); err != nil {
		t.Fatal(err)
	}
	msg := to.nextPush()
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), quote) {
		t.Fatalf("delivered message lacks verified owner words: %s", raw)
	}
}

func TestMessageOwnerWordsRefusesUnverified(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "pi"})
	from, _ := helloPi(t, n, "sender", t.TempDir(), true)
	_, toID := helloPi(t, n, "receiver", t.TempDir(), true)
	_, err := from.call("send", map[string]any{"to": toID, "body": "Please do this", "owner_words": "please remove the old clips"})
	if err == nil || !strings.Contains(err.Error(), "owner") {
		t.Fatalf("unverified owner words were not refused: %v", err)
	}
}
