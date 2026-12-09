package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// A Claude Code session keeps every hook answer in its transcript. The notes
// line goes in once, at the start, and again only when it changes, without the
// charter (decision 0158). It is one short line, so a change sends it whole.
func TestClaudeNotesLineOnceThenAgainOnlyOnChange(t *testing.T) {
	t.Parallel()
	g, n, cli, nativeID := claudeCharterSession(t)
	now := time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC)
	n.d.policy.now = func() time.Time { return now }
	n.d.mu.Lock()
	ls := n.d.sessions[key("claude", nativeID)]
	n.d.mu.Unlock()
	sid := n.d.currentSessionID(ls)
	st := g.gw.Store()
	write := func(name, desc, body string) {
		t.Helper()
		if _, err := st.WriteNote(sid, protocol.NoteWriteRequest{Name: name, Description: desc, Body: body, Scope: "project"}); err != nil {
			t.Fatal(err)
		}
	}
	next := func(prompt string) protocol.PolicyResult {
		t.Helper()
		now = now.Add(time.Minute)
		return claudePrompt(t, cli, nativeID, prompt)
	}
	write("deploy-order", "what ships first", "gateway before nodes")

	first := claudePrompt(t, cli, nativeID, "first")
	if !strings.Contains(first.Charter, "maturity mature") || !strings.Contains(first.Charter, "Your notes (1): deploy-order.") {
		t.Fatalf("the first prompt must carry the charter and the notes line:\n%s", first.Charter)
	}
	if got := next("second"); got.Charter != "" {
		t.Fatalf("nothing changed, yet the prompt carried:\n%s", got.Charter)
	}

	write("release-flow", "how a release ships", "merger tags")
	changed := next("third")
	if strings.Contains(changed.Charter, "maturity") || strings.Contains(changed.Charter, protocol.CharterChangedNotice) {
		t.Fatalf("a note change sent the charter again:\n%s", changed.Charter)
	}
	if !strings.Contains(changed.Charter, "Your notes (2): deploy-order, release-flow.") {
		t.Fatalf("a note change must send the new notes line:\n%s", changed.Charter)
	}
	if got := next("fourth"); got.Charter != "" {
		t.Fatalf("the notes line was repeated:\n%s", got.Charter)
	}

	// A new body or description keeps the line: the session was not told them.
	write("release-flow", "how a release ships and who checks it", "merger tags and publishes")
	if got := next("fifth"); got.Charter != "" {
		t.Fatalf("an update that keeps the name sent:\n%s", got.Charter)
	}

	// After a compaction the summary may have dropped both: send them again.
	cli.mustCall(protocol.MethodCompaction, protocol.CompactionRequest{Harness: "claude", NativeID: nativeID})
	again := next("sixth")
	if !strings.Contains(again.Charter, "release-flow") || !strings.Contains(again.Charter, "maturity mature") {
		t.Fatalf("after a compaction the charter and the notes line must come again:\n%s", again.Charter)
	}
}
