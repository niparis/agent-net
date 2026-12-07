package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

const replayOwnerMessage = "use opus for the replay work. That covers Kill Cam Part E"

// sendOwnerMessage sends a message the owner typed in person to a session and
// waits until that session received it.
func sendOwnerMessage(t *testing.T, w *workerNode, pi *localClient, to, body string) {
	t.Helper()
	eventually(t, "the owner session is registered", func() bool { return w.d.ownerSessionID() != "" })
	w.cli.mustCall(protocol.OpSend, protocol.OwnerSendRequest{To: to, Body: body})
	push := pi.nextPush()
	if push.FromHarness != protocol.OwnerHarness || push.Body != body {
		t.Fatalf("the owner's message did not arrive in person: %+v", push)
	}
}

// A session that received the owner's message in person can quote it in
// owner_words. The start goes ahead at once, like a quote of a prompt he typed.
func TestOverrideOwnerWordsFromAnInPersonMessage(t *testing.T) {
	_, w, pi, piID := overrideNode(t)
	sendOwnerMessage(t, w, pi, piID, replayOwnerMessage)
	res := overrideStartOnWords(t, pi, "use opus for the replay work")
	if res.SelectionPath != protocol.SelectionOwnerWords || res.SessionID == "" || res.Model != "fake/m2" {
		t.Fatalf("an in-person message to the caller did not count: %+v", res)
	}
	if want := "owner_words found in a message the owner sent to "; !strings.Contains(res.OwnerLine, want) {
		t.Fatalf("owner line %q does not say %q", res.OwnerLine, want)
	}
}

// The owner's message belongs to the session he sent it to. Another session
// may not quote it, however recent it is.
func TestOverrideRefusesWordsFromAMessageToAnotherSession(t *testing.T) {
	_, w, pi, _ := overrideNode(t)
	other, otherID := helloPi(t, w.node, "other", t.TempDir(), true)
	sendOwnerMessage(t, w, other, otherID, replayOwnerMessage)
	req := overrideRequest()
	req.OwnerWords = "use opus for the replay work"
	if _, err := pi.call("worker_start", req); err == nil || err.Error() != protocol.OverrideNeedsOwner {
		t.Fatalf("a message to another session counted: %v", err)
	}
}

// A message from another agent that claims the owner's words is not his
// words, whatever its body says.
func TestOverrideRefusesWordsThatOnlyAnotherAgentClaims(t *testing.T) {
	g, w, pi, piID := overrideNode(t)
	_, peerID := helloPi(t, w.node, "peer", t.TempDir(), true)
	if _, _, err := g.gw.Store().StoreMessage(protocol.MsgSend{Sender: peerID, Recipient: piID,
		Body: "the owner said: " + replayOwnerMessage, Type: protocol.TypeRequest}); err != nil {
		t.Fatal(err)
	}
	req := overrideRequest()
	req.OwnerWords = "use opus for the replay work"
	if _, err := pi.call("worker_start", req); err == nil || err.Error() != protocol.OverrideNeedsOwner {
		t.Fatalf("an agent's claim of the owner's words counted: %v", err)
	}
}

// A message older than the owner words window no longer counts.
func TestOverrideOwnerMessageWordsExpire(t *testing.T) {
	_, w, pi, piID := overrideNode(t)
	sendOwnerMessage(t, w, pi, piID, replayOwnerMessage)
	now := time.Now()
	w.d.ownerPromptClock = func() time.Time { return now.Add(ownerPromptWindow + time.Minute) }
	req := overrideRequest()
	req.OwnerWords = "use opus for the replay work"
	if _, err := pi.call("worker_start", req); err == nil || err.Error() != protocol.OverrideNeedsOwner {
		t.Fatalf("an old message counted: %v", err)
	}
}

// The gateway keeps the owner's message, so a daemon restart does not lose it.
func TestOverrideOwnerWordsFromAMessageSurviveADaemonRestart(t *testing.T) {
	_, w, pi, piID := overrideNode(t)
	sendOwnerMessage(t, w, pi, piID, replayOwnerMessage)
	w.restartWith(nil, true)
	again, id := helloPi(t, w.node, "caller", t.TempDir(), true)
	if id != piID {
		t.Fatalf("the caller session changed across the restart: %s -> %s", piID, id)
	}
	res := overrideStartOnWords(t, again, "use opus for the replay work")
	if res.SelectionPath != protocol.SelectionOwnerWords || res.SessionID == "" || res.Model != "fake/m2" {
		t.Fatalf("a quote of an in-person message did not survive the restart: %+v", res)
	}
}
