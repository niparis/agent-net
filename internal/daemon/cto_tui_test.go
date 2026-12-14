package daemon

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// ctoFixture is a CTO that has one conversation, on the fake shared Codex app
// server. id is its thread.
type ctoFixture struct {
	n   *node
	cli *localClient
	f   *fakeShared
	id  string
}

func startCTOFixture(t *testing.T) *ctoFixture {
	t.Helper()
	n, f, _ := startCodexCTONode(t)
	cli := cliClient(t, n)
	setCTOHarness(t, cli, "codex", "gpt-fake")
	return &ctoFixture{n: n, cli: cli, f: f, id: ctoSendID(t, cli, "start")}
}

// writeMessages sets what the CTO's thread holds. Each item has a type, user or
// assistant, and a text.
func (c *ctoFixture) writeMessages(t *testing.T, messages []map[string]any) {
	t.Helper()
	items := []any{}
	for _, m := range messages {
		if m["type"] == "user" {
			items = append(items, map[string]any{"type": "userMessage", "content": []any{map[string]any{"type": "text", "text": m["text"]}}})
		} else {
			items = append(items, map[string]any{"type": "agentMessage", "text": m["text"]})
		}
	}
	c.f.mu.Lock()
	defer c.f.mu.Unlock()
	if c.f.items == nil {
		c.f.items = map[string][]any{}
	}
	c.f.items[c.id] = items
}

// The TUI reads the CTO box through session_text on the CTO session.
func TestCTOSessionTextReturnsTheTimeline(t *testing.T) {
	f := startCTOFixture(t)
	f.writeMessages(t, []map[string]any{
		{"type": "user", "text": "hello from the owner", "time": map[string]any{"created": 1000}},
		{"type": "assistant", "text": "hello back", "time": map[string]any{"created": 2000}},
	})
	if err := f.n.d.recordCTOAction("sent to peer: hello"); err != nil {
		t.Fatal(err)
	}
	var page protocol.TextPage
	if err := json.Unmarshal(f.cli.mustCall("session_text", protocol.TextQuery{SessionID: f.n.d.ctoSessionID(), Limit: 50}), &page); err != nil {
		t.Fatal(err)
	}
	if page.SessionID != f.n.d.ctoSessionID() || page.Harness != "cto" {
		t.Fatalf("page identity: %+v", page)
	}
	var roles, texts []string
	for _, e := range page.Entries {
		roles = append(roles, e.Role+"/"+e.Tool)
		texts = append(texts, e.Text)
	}
	want := []string{"user/", "assistant/", "assistant/cto_action"}
	if !reflect.DeepEqual(roles, want) {
		t.Fatalf("roles = %v, want %v (texts %v)", roles, want, texts)
	}
	if texts[0] != "hello from the owner" || texts[1] != "hello back" || texts[2] != "sent to peer: hello" {
		t.Fatalf("texts = %v", texts)
	}
}

// The old cto_events operator method only served the removed TUI CTO box.
// session_text on the CTO session is the live timeline.
func TestCTOEventsMethodIsGoneAndSessionTextIsLive(t *testing.T) {
	f := startCTOFixture(t)
	f.writeMessages(t, []map[string]any{
		{"type": "user", "text": "hello from the owner", "time": map[string]any{"created": 1000}},
	})
	if protocol.CTOOperatorMethods()["cto_events"] || operatorMethods["cto_events"] {
		t.Fatal("cto_events is still an operator method")
	}
	if _, err := f.cli.call("cto_events", nil); err == nil {
		t.Fatal("cto_events was served")
	}
	var page protocol.TextPage
	if err := json.Unmarshal(f.cli.mustCall("session_text", protocol.TextQuery{SessionID: f.n.d.ctoSessionID(), Limit: 50}), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Entries) != 1 || page.Entries[0].Text != "hello from the owner" {
		t.Fatalf("live timeline = %+v", page.Entries)
	}
}

func TestCTOSessionTextResolvesTheCTOName(t *testing.T) {
	f := startCTOFixture(t)
	var page protocol.TextPage
	if err := json.Unmarshal(f.cli.mustCall("session_text", protocol.TextQuery{SessionID: protocol.CTONodeName}), &page); err != nil {
		t.Fatal(err)
	}
	if page.SessionID != f.n.d.ctoSessionID() {
		t.Fatalf("the name CTO resolved to %q, want %q", page.SessionID, f.n.d.ctoSessionID())
	}
}

func TestCTOSessionEnterAndCTOEnterGiveTheSamePlan(t *testing.T) {
	f := startCTOFixture(t)
	var old, byID, byName protocol.EnterPlan
	if err := json.Unmarshal(f.cli.mustCall("cto_enter", nil), &old); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(f.cli.mustCall("session_enter", protocol.EnterRequest{SessionID: f.n.d.ctoSessionID()}), &byID); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(f.cli.mustCall("session_enter", protocol.EnterRequest{SessionID: protocol.CTONodeName}), &byName); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(old.Argv, byID.Argv) || !reflect.DeepEqual(old.Argv, byName.Argv) {
		t.Fatalf("plans differ:\ncto_enter %v\nsession_enter id %v\nsession_enter name %v", old.Argv, byID.Argv, byName.Argv)
	}
	if byID.Note != old.Note {
		t.Fatalf("notes differ: %q and %q", byID.Note, old.Note)
	}
}

// An owner message to the CTO arrives as the owner's words, not as a peer message.
func TestOwnerSendReachesCTOAsTheOwnersWords(t *testing.T) {
	f := startCTOFixture(t)
	body := "Please review the project status."
	if _, err := f.cli.call("owner_send", protocol.OwnerSendRequest{To: f.n.d.ctoSessionID(), Body: body}); err != nil {
		t.Fatal(err)
	}
	var queued string
	eventually(t, "owner message in the CTO conversation", func() bool {
		for _, q := range f.f.queue() {
			if q.Thread == f.id && strings.Contains(q.Text, body) {
				queued = q.Text
			}
		}
		return queued != ""
	})
	if strings.Contains(queued, "Message from another agent") {
		t.Fatalf("the owner's message was framed as a peer message:\n%s", queued)
	}
}

// session_text masks secrets in the CTO timeline like any other session.
func TestCTOSessionTextMasksSecrets(t *testing.T) {
	f := startCTOFixture(t)
	f.writeMessages(t, []map[string]any{
		{"type": "user", "text": "use sk-abcdefghijklmnopqrstuvwxyz123456 now", "time": map[string]any{"created": 1000}},
	})
	var page protocol.TextPage
	if err := json.Unmarshal(f.cli.mustCall("session_text", protocol.TextQuery{SessionID: f.n.d.ctoSessionID(), Limit: 50}), &page); err != nil {
		t.Fatal(err)
	}
	for _, e := range page.Entries {
		if strings.Contains(e.Text, "sk-abcdefghijklmnopqrstuvwxyz123456") {
			t.Fatalf("secret not masked: %q", e.Text)
		}
	}
}

// startBlockConversation writes the conversation of a new CTO: its first owner
// message carries the start block the model reads: the charter and the note
// titles.
const (
	ctoStartCharter = "[agent-net] Your agent charter:\npurpose: run the network\nrules: plain English"
	ctoStartNotes   = "[agent-net] Your notes (1): deploy-order. Read one with agent_notes_find; save one with agent_note_write."
	ctoStartOwner   = "please check the release"
)

func writeCTOStartBlockConversation(t *testing.T, f *ctoFixture) {
	t.Helper()
	block := joinCharter(ctoStartCharter, ctoStartNotes)
	writeCTOConversation(t, f, prependStartBlock(block, ctoStartOwner))
}

// writeCTOConversation writes a conversation whose first owner message is first.
func writeCTOConversation(t *testing.T, f *ctoFixture, first string) {
	t.Helper()
	f.writeMessages(t, []map[string]any{
		{"type": "user", "text": first, "time": map[string]any{"created": 1000}},
		{"type": "assistant", "text": "on it", "time": map[string]any{"created": 2000}},
		{"type": "user", "text": "a later message", "time": map[string]any{"created": 3000}},
	})
}

// ctoTimelineEntries reads the CTO timeline through session_text, the way the
// TUI does.
func ctoTimelineEntries(t *testing.T, cli *localClient) []protocol.TextEntry {
	t.Helper()
	var page protocol.TextPage
	if err := json.Unmarshal(cli.mustCall("session_text", protocol.TextQuery{SessionID: protocol.CTONodeName, Limit: 500}), &page); err != nil {
		t.Fatal(err)
	}
	return page.Entries
}

// ctoTimelineText joins the timeline text, for a contains check.
func ctoTimelineText(t *testing.T, cli *localClient) string {
	t.Helper()
	var texts []string
	for _, e := range ctoTimelineEntries(t, cli) {
		texts = append(texts, e.Text)
	}
	return strings.Join(texts, "\n")
}

// ctoTimelineActions returns the graph action lines the timeline shows.
func ctoTimelineActions(t *testing.T, cli *localClient) []string {
	t.Helper()
	out := []string{}
	for _, e := range ctoTimelineEntries(t, cli) {
		if e.Tool == "cto_action" {
			out = append(out, e.Text)
		}
	}
	return out
}

// A CTO with no agent charter gets its notes alone in the start block. The
// timeline still shows only the owner's words.
func TestCTOSessionTextHidesAStartBlockWithoutACharter(t *testing.T) {
	f := startCTOFixture(t)
	writeCTOConversation(t, f, prependStartBlock(ctoStartNotes, ctoStartOwner))
	got := []string{}
	for _, e := range ctoTimelineEntries(t, f.cli) {
		got = append(got, e.Text)
	}
	want := []string{ctoStartOwner, "on it", "a later message"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("timeline = %q, want %q", got, want)
	}
}

// The CTO timeline shows the owner's own text, not the start block the daemon
// puts in front of the first turn for the model. A message with no block is
// unchanged. The CTO box reads session_text, so it hides the block the same way.
func TestCTOSessionTextHidesTheStartBlock(t *testing.T) {
	f := startCTOFixture(t)
	writeCTOStartBlockConversation(t, f)
	var page protocol.TextPage
	if err := json.Unmarshal(f.cli.mustCall("session_text", protocol.TextQuery{SessionID: f.n.d.ctoSessionID(), Limit: 50}), &page); err != nil {
		t.Fatal(err)
	}
	got := []string{}
	for _, e := range page.Entries {
		got = append(got, e.Text)
	}
	want := []string{ctoStartOwner, "on it", "a later message"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("page = %q, want %q", got, want)
	}
}

// A machine that hosted the CTO before the owner moved it must relay to the
// machine that holds it, not start a second CTO.
func TestCTORoutesToTheMachineThatHostsIt(t *testing.T) {
	t.Setenv("AGENT_NET_CONFIG_DIR", t.TempDir())
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{detect: fakeInventory, interval: time.Hour})
	other, _, err := g.gw.Store().CreateNode("other-host", "linux")
	if err != nil {
		t.Fatal(err)
	}
	id, err := g.gw.Store().RegisterCTOSession(other)
	if err != nil {
		t.Fatal(err)
	}
	if err := n.d.storeCTOSessionID(id); err != nil {
		t.Fatal(err)
	}
	if n.d.ctoOnThisNode(context.Background()) {
		t.Fatal("this machine thinks it still holds the CTO")
	}
}
