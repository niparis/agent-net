package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// ctoHistoryDaemon is a daemon with only its state, for the save and the merge
// of the CTO's timeline.
func ctoHistoryDaemon(t *testing.T) *Daemon {
	t.Helper()
	st, err := openState(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.close() })
	return &Daemon{st: st}
}

func ctoTextMessage(text string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"type":"user","text":%q}`, text))
}

// saveCTOConversationText stores conversation as the harness's current one and
// saves one message of it.
func saveCTOConversationText(t *testing.T, d *Daemon, harness, conversation, text string) {
	t.Helper()
	if err := d.setCTOConversation(harness, conversation); err != nil {
		t.Fatal(err)
	}
	if err := d.saveCTOHistory(harness, protocol.CTOEvents{Messages: []json.RawMessage{ctoTextMessage(text)}}); err != nil {
		t.Fatal(err)
	}
}

// A save replaces the saved rows of the conversation it saves, and keeps the
// rows of the harness's earlier conversations.
func TestCTOHistorySaveReplacesOnlyItsConversation(t *testing.T) {
	d := ctoHistoryDaemon(t)
	saveCTOConversationText(t, d, "codex", "thread-old", "words of the old thread")
	saveCTOConversationText(t, d, "codex", "thread-new", "first save of the new thread")
	saveCTOConversationText(t, d, "codex", "thread-new", "second save of the new thread")
	out, err := d.mergeCTOHistory(protocol.CTOEvents{}, "codex", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(out.Messages)
	for text, want := range map[string]int{"words of the old thread": 1, "first save of the new thread": 0, "second save of the new thread": 1} {
		if got := strings.Count(string(raw), text); got != want {
			t.Errorf("%q is in the timeline %d times, want %d: %s", text, got, want, raw)
		}
	}
}

// The timeline of the active harness shows the saved rows of its earlier
// conversations, and leaves out the saved copy of the conversation it reads
// live, so no message shows twice. Another harness's history is left out.
func TestCTOHistoryMergeShowsEarlierConversationsOfTheActiveHarness(t *testing.T) {
	d := ctoHistoryDaemon(t)
	saveCTOConversationText(t, d, "codex", "thread-old", "words of the old thread")
	saveCTOConversationText(t, d, "codex", "thread-new", "words of the live thread")
	saveCTOConversationText(t, d, "claude", "claude-session", "words of another harness")
	live := protocol.CTOEvents{Messages: []json.RawMessage{ctoTextMessage("words of the live thread")}, Actions: []protocol.CTOAction{}}
	out, err := d.mergeCTOHistory(live, "codex", "thread-new", 0)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(out.Messages)
	for _, text := range []string{"words of the old thread", "words of the live thread"} {
		if got := strings.Count(string(raw), text); got != 1 {
			t.Errorf("%q is in the timeline %d times, want once: %s", text, got, raw)
		}
	}
	if strings.Contains(string(raw), "words of another harness") {
		t.Errorf("another harness's history is in the timeline: %s", raw)
	}
}

// stopCodexCTOQuietly ends the Codex app server the way an idle stop or a
// crash does, not the owner's stop.
func stopCodexCTOQuietly(n *node) {
	n.d.stopRoleCodex(n.d.ctoCodexServer(), "idle")
}

// cto_new starts a new conversation, and the messages of the one before stay in
// the timeline.
func TestCTONewKeepsTheEarlierConversationInTheTimeline(t *testing.T) {
	n, _ := startCodexCTONode(t)
	cli := cliClient(t, n)
	setCTOHarness(t, cli, "codex", "gpt-fake")
	first := ctoSendID(t, cli, "before the new conversation")
	ctoTimelineShows(t, cli, "before the new conversation")
	cli.mustCall(protocol.OpCTONew, nil)
	if second := ctoSendID(t, cli, "after the new conversation"); second == first {
		t.Fatalf("cto_new kept thread %s", first)
	}
	ctoTimelineShows(t, cli, "before the new conversation", "after the new conversation")
}

// codexFallbackNode is a Codex CTO node whose role gate answers pick once
// fallback is set.
func codexFallbackNode(t *testing.T, pick protocol.RolePickResult) (*node, *localClient, *atomic.Bool) {
	t.Helper()
	fallback := &atomic.Bool{}
	n, _ := startCodexCTONode(t, func(c *Config) {
		c.testGatewayCall = func(_ context.Context, typ string, _ any) (json.RawMessage, bool, error) {
			if typ != "worker.role.pick" || !fallback.Load() {
				return nil, false, nil
			}
			raw, err := json.Marshal(pick)
			return raw, true, err
		}
	})
	cli := cliClient(t, n)
	setCTOHarness(t, cli, "codex", "gpt-fake")
	return n, cli, fallback
}

// A fallback that starts a new conversation on the same harness keeps the old
// conversation in the timeline.
func TestCTOFallbackToANewConversationKeepsTheOldOne(t *testing.T) {
	n, cli, fallback := codexFallbackNode(t, protocol.RolePickResult{Harness: "codex", Provider: protocol.ProfileProvider("codex", "gpt-fake"), Model: "gpt-fake", NewConversation: true})
	first := ctoSendID(t, cli, "before the fallback")
	ctoTimelineShows(t, cli, "before the fallback")
	stopCodexCTOQuietly(n)
	fallback.Store(true)
	if second := ctoSendID(t, cli, "after the fallback"); second == first {
		t.Fatalf("the fallback kept thread %s", first)
	}
	ctoTimelineShows(t, cli, "before the fallback", "after the fallback")
}

// A conversation made before the CTO had a network ID moves to that ID when it
// is registered. One already under the new ID is not overwritten.
func TestCTORegistrationMovesTheEarlierConversations(t *testing.T) {
	d := ctoHistoryDaemon(t)
	for harness, native := range map[string]string{"claude": "before-registration", "opencode": "older-opencode"} {
		if err := d.setCTOConversation(harness, native); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.st.db.Exec(`INSERT INTO session_conversations(session_id,harness,native_id) VALUES('s_cto_net','opencode','newer-opencode')`); err != nil {
		t.Fatal(err)
	}
	if err := d.rekeyCTOConversations("s_cto_net"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.st.db.Exec(`INSERT INTO cto_network(id,session_id) VALUES(1,'s_cto_net')`); err != nil {
		t.Fatal(err)
	}
	for harness, want := range map[string]string{"claude": "before-registration", "opencode": "newer-opencode"} {
		if got, err := d.ctoConversation(harness); err != nil || got != want {
			t.Errorf("%s conversation = %q %v, want %q", harness, got, err, want)
		}
	}
}
