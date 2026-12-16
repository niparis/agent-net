package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/niparis/agent-net/internal/protocol"
)

// Pages have no overlap and no gap: three pages of 25, 25 and 10 cover the 60
// matching messages once each, in the same order.
func TestMessagesFindPagesHaveNoOverlapOrGap(t *testing.T) {
	t.Setenv("CLAUDE_CODE_SESSION_ID", "n_me")
	f := roReadFixture()
	cs := connect(t, f.call)

	var got []string
	cursor := ""
	for page := 0; page < 3; page++ {
		out := roCall(t, cs, "agent_messages_find", map[string]any{"limit": 25, "cursor": cursor})
		got = append(got, roPageIDs(t, out)...)
		if total := int(out["total"].(float64)); total != 60 {
			t.Fatalf("page %d total = %d, want 60", page, total)
		}
		next, _ := out["next_cursor"].(string)
		if page < 2 {
			if next == "" {
				t.Fatalf("page %d has no next_cursor", page)
			}
			if note, _ := out["note"].(string); !strings.Contains(note, "next_cursor") {
				t.Errorf("page %d has no page-cut note: %q", page, note)
			}
		} else if next != "" {
			t.Fatalf("last page has next_cursor %q", next)
		}
		cursor = next
	}
	if len(got) != 60 {
		t.Fatalf("got %d messages over three pages", len(got))
	}
	seen := map[string]bool{}
	for i, id := range got {
		if seen[id] {
			t.Fatalf("message %s appears twice", id)
		}
		seen[id] = true
		if want := fmt.Sprintf("m_%02d", 59-i); id != want {
			t.Fatalf("page item %d = %s, want %s (newest first, no gap)", i, id, want)
		}
	}
}

// A cursor is bound to the caller and the filters. Reusing it with another
// filter is refused with an actionable error.
func TestMessageCursorRefusedWithOtherFilters(t *testing.T) {
	t.Setenv("CLAUDE_CODE_SESSION_ID", "n_me")
	f := roReadFixture()
	cs := connect(t, f.call)
	out := roCall(t, cs, "agent_messages_find", map[string]any{"limit": 5, "direction": "out"})
	cursor, _ := out["next_cursor"].(string)
	if cursor == "" {
		t.Fatal("no cursor")
	}
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "agent_messages_find",
		Arguments: map[string]any{"limit": 5, "direction": "in", "cursor": cursor}})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Fatalf("a cursor from another query was accepted: %+v", res.StructuredContent)
	}
	text := ""
	for _, content := range res.Content {
		if item, ok := content.(*mcp.TextContent); ok {
			text += item.Text
		}
	}
	if !strings.Contains(strings.ToLower(text), "cursor") {
		t.Fatalf("the error does not mention the cursor: %q", text)
	}
}

// agent_messages_find returns a 20 KB body in UTF-8-safe chunks that join back to
// the original bytes.
func TestMessageGetBodyChunksKeepUTF8(t *testing.T) {
	t.Setenv("CLAUDE_CODE_SESSION_ID", "n_me")
	f := roReadFixture()
	unit := "aé日🙂z"
	body := strings.Repeat(unit, 4000)
	if len(body) < 20*1024 {
		t.Fatalf("fixture body is only %d bytes", len(body))
	}
	f.message = roMessageAt("m_big", time.Date(2026, 1, 1, 11, 0, 0, 0, time.UTC), "s_peer", "s_me", body)
	cs := connect(t, f.call)

	var joined strings.Builder
	cursor := ""
	chunks := 0
	for {
		args := map[string]any{"message": "m_big", "max_bytes": 257}
		if cursor != "" {
			args["body_cursor"] = cursor
		}
		out := roCall(t, cs, "agent_messages_find", args)
		msg := out["message"].(map[string]any)
		chunk := msg["body"].(string)
		if len(chunk) > 257 {
			t.Fatalf("chunk %d is %d bytes, over max_bytes", chunks, len(chunk))
		}
		if !utf8.ValidString(chunk) {
			t.Fatalf("chunk %d splits a UTF-8 character", chunks)
		}
		joined.WriteString(chunk)
		truncated := out["body_truncated"].(bool)
		next, _ := out["next_body_cursor"].(string)
		if truncated != (next != "") {
			t.Fatalf("chunk %d: body_truncated=%v with next cursor %q", chunks, truncated, next)
		}
		chunks++
		if next == "" {
			break
		}
		cursor = next
		if chunks > 200 {
			t.Fatal("body chunking does not end")
		}
	}
	if joined.String() != body {
		t.Fatalf("the chunks do not join back to the body: %d bytes, want %d", joined.Len(), len(body))
	}
	if chunks < 2 {
		t.Fatalf("a 20 KB body came in %d chunk(s)", chunks)
	}
}

// A body cursor from one message is refused for another message.
func TestBodyCursorBoundToItsMessage(t *testing.T) {
	t.Setenv("CLAUDE_CODE_SESSION_ID", "n_me")
	f := roReadFixture()
	f.message = roMessageAt("m_big", time.Date(2026, 1, 1, 11, 0, 0, 0, time.UTC), "s_peer", "s_me", strings.Repeat("word ", 4000))
	cs := connect(t, f.call)
	out := roCall(t, cs, "agent_messages_find", map[string]any{"message": "m_big", "max_bytes": 256})
	cursor, _ := out["next_body_cursor"].(string)
	if cursor == "" {
		t.Fatal("no body cursor")
	}
	f.message = roMessageAt("m_other", time.Date(2026, 1, 1, 11, 0, 1, 0, time.UTC), "s_peer", "s_me", "short")
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "agent_messages_find",
		Arguments: map[string]any{"message": "m_other", "body_cursor": cursor}})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Fatal("a body cursor from another message was accepted")
	}
}

// agent_messages_find shows the gateway's cited message notes next to the body.
func TestMessageGetShowsCitedNotes(t *testing.T) {
	t.Setenv("CLAUDE_CODE_SESSION_ID", "n_me")
	f := roReadFixture()
	f.message = roMessageAt("m_fwd", time.Date(2026, 1, 1, 11, 0, 0, 0, time.UTC), "s_peer", "s_me", "see m_c0f041a063cd1359")
	f.message.CitedNotes = []string{"cited m_c0f041a063cd1359: from a (session s_a) to b at 2026-01-01 10:00 UTC, request: \"ok\""}
	cs := connect(t, f.call)
	msg := roCall(t, cs, "agent_messages_find", map[string]any{"message": "m_fwd"})["message"].(map[string]any)
	notes, _ := msg["notes"].([]any)
	if len(notes) != 1 || notes[0] != f.message.CitedNotes[0] || msg["body"] != "see m_c0f041a063cd1359" {
		t.Fatalf("message: %v", msg)
	}
}

// agent_messages_find lists attachments and reads one as text, page by page,
// with a cursor; the pages join back to the file.
func TestMessageGetReadsAttachmentPages(t *testing.T) {
	t.Setenv("CLAUDE_CODE_SESSION_ID", "n_me")
	f := roReadFixture()
	text := strings.Repeat("line of the design\n", 60)
	f.message = roMessageAt("m_files", time.Date(2026, 1, 1, 11, 0, 0, 0, time.UTC), "s_peer", "s_me", "see the file")
	f.message.Files = []protocol.FileEntry{{ID: "f1", Name: "design.md", Size: int64(len(text)), SHA256: strings.Repeat("a", 64)}, {ID: "f2", Name: "other.md", Size: 1, SHA256: strings.Repeat("b", 64)}}
	f.files = map[string]string{"design.md": text, "other.md": "x"}
	cs := connect(t, f.call)

	first := roCall(t, cs, "agent_messages_find", map[string]any{"message": "m_files"})
	if _, has := first["file"]; has || len(first["files"].([]any)) != 2 {
		t.Fatalf("a read without file lists the files and reads none: %v", first)
	}
	var joined strings.Builder
	cursor := ""
	for pages := 0; ; pages++ {
		if pages > 50 {
			t.Fatal("file paging does not end")
		}
		args := map[string]any{"message": "m_files", "file": "design.md", "max_bytes": 256}
		if cursor != "" {
			args["file_cursor"] = cursor
		}
		file := roCall(t, cs, "agent_messages_find", args)["file"].(map[string]any)
		joined.WriteString(file["text"].(string))
		cursor, _ = file["next_file_cursor"].(string)
		if cursor == "" {
			break
		}
	}
	if joined.String() != text {
		t.Fatalf("the pages do not join back to the file: %d bytes, want %d", joined.Len(), len(text))
	}

	// A cursor belongs to its file, and a name outside the manifest is refused.
	file := roCall(t, cs, "agent_messages_find", map[string]any{"message": "m_files", "file": "design.md", "max_bytes": 256})["file"].(map[string]any)
	for name, args := range map[string]map[string]any{
		"cursor of another file": {"message": "m_files", "file": "other.md", "file_cursor": file["next_file_cursor"]},
		"unknown file":           {"message": "m_files", "file": "../design.md"},
		"cursor without file":    {"message": "m_files", "file_cursor": file["next_file_cursor"]},
	} {
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "agent_messages_find", Arguments: args})
		if err != nil || !res.IsError {
			t.Errorf("%s was accepted: %v %v", name, err, res)
		}
	}
}

func TestMessagesFindPeerAvoidsUnrelatedPages(t *testing.T) {
	t.Setenv("CLAUDE_CODE_SESSION_ID", "n_me")
	f := roReadFixture()
	f.messages = nil
	for i := 0; i < 50000; i++ {
		peer := "s_other"
		if i%10000 == 0 {
			peer = "s_peer"
		}
		f.messages = append(f.messages, roMessageAt(fmt.Sprintf("m_%05d", i), time.Date(2026, 1, 1, 0, 0, i, 0, time.UTC), peer, "s_me", "hello"))
	}
	calls := 0
	call := func(ctx context.Context, method string, params any) (json.RawMessage, error) {
		if method == "messages" {
			calls++
		}
		return f.call(ctx, method, params)
	}
	out, err := ServeRead(context.Background(), protocol.MethodMessagesFind, json.RawMessage(`{"with":"s_peer"}`), ReadCaller{SessionID: "s_me"}, call)
	if err != nil {
		t.Fatal(err)
	}
	result := out.(roMessagesFindOut)
	if calls != 1 || result.Total != 5 || len(result.Items) != 5 {
		t.Fatalf("calls=%d total=%d items=%d", calls, result.Total, len(result.Items))
	}
}

func TestMessagesFindLargePeerHistoryPagesMatches(t *testing.T) {
	t.Setenv("CLAUDE_CODE_SESSION_ID", "n_me")
	f := roReadFixture()
	f.messages = nil
	for i := 0; i < 201; i++ {
		f.messages = append(f.messages, roMessageAt(fmt.Sprintf("m_%03d", i), time.Date(2026, 1, 1, 0, 0, i, 0, time.UTC), "s_peer", "s_me", "hello"))
	}
	calls := 0
	call := func(ctx context.Context, method string, params any) (json.RawMessage, error) {
		if method == "messages" {
			calls++
		}
		return f.call(ctx, method, params)
	}
	out, err := ServeRead(context.Background(), protocol.MethodMessagesFind, json.RawMessage(`{"with":"s_peer"}`), ReadCaller{SessionID: "s_me"}, call)
	if err != nil {
		t.Fatal(err)
	}
	if got := out.(roMessagesFindOut).Total; got != 201 {
		t.Fatalf("total = %d, want 201", got)
	}
	if calls != 2 {
		t.Fatalf("messages calls = %d, want 2", calls)
	}
}

// A list in full detail carries each message's whole body; concise keeps the
// first line. A body over max_bytes comes back as one chunk, marked cut.
func TestMessagesFindFullDetailReturnsWholeBody(t *testing.T) {
	t.Setenv("CLAUDE_CODE_SESSION_ID", "n_me")
	f := roReadFixture()
	body := "first line\nsecond line\nthird line"
	f.messages = []protocol.Message{roMessageAt("m_full", time.Date(2026, 1, 1, 11, 0, 0, 0, time.UTC), "s_peer", "s_me", body)}
	cs := connect(t, f.call)

	concise := roPageItems(t, roCall(t, cs, "agent_messages_find", map[string]any{}))[0]
	roFrame(t, "list (concise) row", concise)
	if concise["text"] != "first line" || concise["truncated"] != true {
		t.Errorf("concise row text = %q truncated = %v, want the first line, cut", concise["text"], concise["truncated"])
	}
	full := roPageItems(t, roCall(t, cs, "agent_messages_find", map[string]any{"detail": "full"}))[0]
	roFrame(t, "list (detail full) row", full)
	if full["text"] != body || full["truncated"] != false {
		t.Errorf("full row text = %q truncated = %v, want the whole body, not cut", full["text"], full["truncated"])
	}

	long := strings.Repeat("aé日🙂z", 1000)
	f.messages = []protocol.Message{roMessageAt("m_long", time.Date(2026, 1, 1, 11, 0, 1, 0, time.UTC), "s_peer", "s_me", long)}
	cut := roPageItems(t, roCall(t, cs, "agent_messages_find", map[string]any{"detail": "full", "max_bytes": 256}))[0]
	roFrame(t, "list (detail full, max_bytes 256) row", cut)
	text, _ := cut["text"].(string)
	if len(text) > 256 || !utf8.ValidString(text) || cut["truncated"] != true {
		t.Errorf("a %d-byte body at max_bytes 256 came back as %d bytes (valid %v), truncated %v", len(long), len(text), utf8.ValidString(text), cut["truncated"])
	}
}

// The by-id read names both parties with their current session names, as the
// list does, not with the name stored when the message was sent.
func TestMessageReadNamesUseCurrentSessionNames(t *testing.T) {
	t.Setenv("CLAUDE_CODE_SESSION_ID", "n_me")
	f := roReadFixture()
	message := roMessageAt("m_renamed", time.Date(2026, 1, 1, 11, 0, 0, 0, time.UTC), "s_peer", "s_me", "hello")
	message.FromName = "Video Rendering Script Execution Status"
	f.messages = []protocol.Message{message}
	f.message = message
	cs := connect(t, f.call)

	listed := roPageItems(t, roCall(t, cs, "agent_messages_find", map[string]any{}))[0]
	roFrame(t, "list row", listed)
	if from := listed["from"].(map[string]any); from["name"] != "peer" {
		t.Fatalf("list names the sender %q, want the current name peer", from["name"])
	}
	out := roCall(t, cs, "agent_messages_find", map[string]any{"id": "m_renamed"})
	roFrame(t, "read by id", out)
	for name, row := range map[string]map[string]any{"items[0]": roPageItems(t, out)[0], "message": out["message"].(map[string]any)} {
		if from := row["from"].(map[string]any); from["name"] != "peer" {
			t.Errorf("%s names the sender %q, want the current name peer", name, from["name"])
		}
		if to := row["to"].(map[string]any); to["name"] != "me" {
			t.Errorf("%s names the recipient %q, want the current name me", name, to["name"])
		}
	}
}
