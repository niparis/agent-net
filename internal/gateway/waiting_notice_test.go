package gateway

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// setWait stores bob's wait as his daemon reports it with a session sync.
func setWait(t *testing.T, s *Store, session string, w *protocol.Waiting) {
	t.Helper()
	node := mustNode(t, s, session)
	if _, err := s.UpsertSession(node, protocol.SessionInfo{Harness: "pi", NativeID: "nb", Name: "bob", Waiting: w}); err != nil {
		t.Fatal(err)
	}
}

// deliver sends a request and reports it delivered, as bob's daemon does.
func deliver(t *testing.T, s *Store, from, to, key string) (protocol.Message, protocol.Message, bool) {
	t.Helper()
	m := sendBody(t, s, from, to, key, "please review the branch")
	notice, noticed, err := s.ApplyDeliveryReport(m.ID, protocol.StateDelivered, "")
	if err != nil {
		t.Fatal(err)
	}
	return m, notice, noticed
}

// A daemon that restarts reports the same wait with a new start time. The
// gateway keeps the first one, so the wait is one period.
func TestSessionSyncKeepsTheStartOfTheSameWait(t *testing.T) {
	t.Parallel()
	s, c := newTestStore(t)
	_, b := twoSessions(t, s)
	first := c.t.Add(-10 * time.Minute).Unix()
	setWait(t, s, b, &protocol.Waiting{Kind: protocol.WaitingQuestion, Text: "Merge?", Since: first})
	setWait(t, s, b, &protocol.Waiting{Kind: protocol.WaitingQuestion, Text: "Merge?", Since: c.t.Unix()})
	got, _, err := s.Agent(b)
	if err != nil || got.Waiting == nil || got.Waiting.Since != first {
		t.Fatalf("same wait: %+v %v", got.Waiting, err)
	}
	setWait(t, s, b, &protocol.Waiting{Kind: protocol.WaitingQuestion, Text: "Deploy?", Since: c.t.Unix()})
	got, _, err = s.Agent(b)
	if err != nil || got.Waiting == nil || got.Waiting.Since != c.t.Unix() {
		t.Fatalf("new question: %+v %v", got.Waiting, err)
	}
}

func TestSessionRowsSayWaitingForItsUser(t *testing.T) {
	t.Parallel()
	s, c := newTestStore(t)
	_, b := twoSessions(t, s)
	setWait(t, s, b, &protocol.Waiting{Kind: protocol.WaitingQuestion, Text: "OWNER_ONLY merge?", Since: c.t.Unix()})
	page, err := s.FindSessions(protocol.SessionsFindRequest{Text: "bob"})
	if err != nil {
		t.Fatal(err)
	}
	checkOutput(t, "agent_sessions_find", page)
	if len(page.Items) != 1 {
		t.Fatalf("rows: %+v", page.Items)
	}
	row := page.Items[0]
	if row.Status != protocol.StatusWaitingForUser || row.Waiting == nil ||
		row.Waiting.Kind != protocol.WaitingQuestion || row.Waiting.Since != "2026-10-28T12:00:00Z" {
		t.Fatalf("waiting row: %+v %+v", row, row.Waiting)
	}
	full, err := s.FindSessions(protocol.SessionsFindRequest{Session: b})
	if err != nil {
		t.Fatal(err)
	}
	checkOutput(t, "agent_sessions_find", full)
	if len(full.Items) != 1 || full.Items[0].Status != protocol.StatusWaitingForUser || full.Items[0].Waiting == nil {
		t.Fatalf("full row: %+v", full.Items)
	}
	// The question is for the owner only.
	for _, v := range []any{page, full} {
		if raw, _ := json.Marshal(v); strings.Contains(string(raw), "OWNER_ONLY") {
			t.Fatalf("an agent read quotes the question: %s", raw)
		}
	}
	// The owner's TUI reads the session directly and still sees the text.
	tui, ok, err := s.Agent(b)
	if err != nil || !ok || tui.Waiting == nil || tui.Waiting.Kind != protocol.WaitingQuestion ||
		tui.Waiting.Text != "OWNER_ONLY merge?" {
		t.Fatalf("owner read: %+v %v %v", tui.Waiting, ok, err)
	}
	setWait(t, s, b, nil)
	after, err := s.GetSession(protocol.SessionGetRequest{Session: b})
	if err != nil {
		t.Fatal(err)
	}
	if after.Session.Status == protocol.StatusWaitingForUser || after.Session.Waiting != nil {
		t.Fatalf("row after the wait: %+v", after.Session)
	}
}
