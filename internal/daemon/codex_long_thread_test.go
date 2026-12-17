package daemon

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// fakeBulk is larger than the daemon reads in one reply, so a reply that holds
// it ends the connection, as a long history does on the real app server.
const fakeBulk = 33 << 20

// fakeTurn is a completed turn: the user's message, an image of bulk bytes that
// the agent made, and its answer.
func fakeTurn(clientID, user, answer string, bulk int) map[string]any {
	return map[string]any{"status": "completed", "items": []any{
		map[string]any{"type": "userMessage", "clientId": clientID, "content": []any{map[string]any{"type": "text", "text": user}}},
		map[string]any{"type": "imageGeneration", "result": strings.Repeat("A", bulk)},
		map[string]any{"type": "agentMessage", "phase": "final_answer", "text": answer},
	}}
}

// fakeTurnsPage answers thread/turns/list over turns, held oldest first, as the
// app server does: newest first unless asked, and the summary view keeps only
// the first user message and the last answer of a turn.
func fakeTurnsPage(turns []any, p map[string]any) map[string]any {
	turns = slices.Clone(turns)
	if p["sortDirection"] != "asc" {
		slices.Reverse(turns)
	}
	cursor, _ := p["cursor"].(string)
	from, _ := strconv.Atoi(cursor)
	to := len(turns)
	if limit, ok := p["limit"].(float64); ok && from+int(limit) < to {
		to = from + int(limit)
	}
	data := []any{}
	for _, t := range turns[from:to] {
		turn := t.(map[string]any)
		if p["itemsView"] != "full" {
			var user, answer any
			for _, it := range turn["items"].([]any) {
				switch it.(map[string]any)["type"] {
				case "userMessage":
					if user == nil {
						user = it
					}
				case "agentMessage":
					answer = it
				}
			}
			items := []any{}
			for _, it := range []any{user, answer} {
				if it != nil {
					items = append(items, it)
				}
			}
			turn = map[string]any{"status": turn["status"], "items": items}
		}
		data = append(data, turn)
	}
	var next any
	if to < len(turns) {
		next = strconv.Itoa(to)
	}
	return map[string]any{"data": data, "nextCursor": next}
}

func (f *fakeShared) setTurns(thread string, turns ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.history == nil {
		f.history = map[string][]any{}
	}
	f.history[thread] = turns
}

// A thread whose history is too large for one reply is adopted once and its
// delivery is confirmed, both without losing the link to the app server.
func TestCodexLongThreadKeepsTheLink(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	f := startFakeShared(t)
	f.set(fakeThread{ID: "t-open", Cwd: "/work/api", Status: "idle", Source: "cli"})
	m := protocol.Message{ID: "msg-long", Body: "check", From: "agent-a"}
	f.setTurns("t-open", fakeTurn(m.ID, "check", "done", fakeBulk))
	n, logs := codexConfirmNode(t, g, f, true)
	// Adoption ends before the first listing, so the session implies it.
	if !n.d.holdsOwnerCodex("t-open") {
		t.Fatalf("the long thread is not held:\n%s", logs.String())
	}
	codexDeliver(t, n, m)
	eventually(t, "the delivery confirmed", func() bool { return len(logs.lines("session.delivery_confirmed msg="+m.ID)) == 1 })
	if lines := logs.lines("lost the shared app server", "session.delivery_check_failed"); len(lines) != 0 {
		t.Fatalf("the link did not stay up: %v", lines)
	}
}

// A message whose send loses the link is sent once more on the next link, and
// only when the app server does not have it already.
func TestCodexDeliveryWhenTheLinkEndsMidSend(t *testing.T) {
	const thread = "t-open"
	for _, tc := range []struct {
		name string
		// what the fake does with each thread/queue/add, in order
		sends  []string
		copies int
		detail string
	}{
		{"before the message is queued", []string{"drop"}, 1, ""},
		{"after the message is queued", []string{"queue and drop"}, 1, ""},
		{"after a turn took the message", []string{"take and drop"}, 1, ""},
		{"and the retry is refused", []string{"drop", "refuse"}, 0, "codex refused the message: queue is full"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := startGateway(t, t.TempDir(), "")
			f := startFakeShared(t)
			f.set(fakeThread{ID: thread, Cwd: "/work/api", Status: "idle", Source: "cli"})
			n, _ := codexConfirmNode(t, g, f, false)
			f.mu.Lock()
			f.sends = tc.sends
			f.mu.Unlock()
			m := protocol.Message{ID: "msg-cut", Body: "check", From: "agent-a"}
			info := protocol.SessionInfo{Harness: "codex", NativeID: thread, SessionID: n.d.SessionID("codex", thread)}
			res := n.d.adapters["codex"].(*codexAdapter).Deliver(context.Background(), info, m)
			if res.Delivered != (tc.detail == "") || res.Detail != tc.detail {
				t.Fatalf("result: %+v, want detail %q", res, tc.detail)
			}
			if got := queuedCopies(f, m.ID); got != tc.copies {
				t.Fatalf("the message was queued %d times, want %d", got, tc.copies)
			}
		})
	}
}
