package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/niparis/agent-net/internal/protocol"
)

func lastText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if len(res.Content) == 0 {
		t.Fatalf("no content: %+v", res)
	}
	tc, ok := res.Content[len(res.Content)-1].(*mcp.TextContent)
	if !ok {
		t.Fatalf("last content is %T", res.Content[len(res.Content)-1])
	}
	return tc.Text
}

func hasReminder(res *mcp.CallToolResult) bool {
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok && tc.Text == AnnounceReminder {
			return true
		}
	}
	return false
}

// Until the session announces, every agent-net tool result ends with the
// reminder line - errors too. After a successful announce it is gone.
func TestReminderUntilAnnounce(t *testing.T) {
	cs := connect(t, func(ctx context.Context, method string, params any) (json.RawMessage, error) {
		if method == "send" {
			return nil, errors.New("gateway says no")
		}
		if method == "announce" {
			raw, _ := json.Marshal(params)
			var m map[string]any
			json.Unmarshal(raw, &m)
			if m["task"] == "bad" {
				return nil, errors.New("rejected")
			}
		}
		return json.RawMessage(`{"ok":true}`), nil
	})
	ctx := context.Background()
	call := func(name string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"agent_sessions_find", nil},
		{"agent_machines_find", nil},
		{"agent_message_send", map[string]any{"to": "s_x", "body": "hi"}}, // an error result
	} {
		res := call(c.tool, c.args)
		if got := lastText(t, res); got != AnnounceReminder {
			t.Errorf("%s before announce: last line %q, want the reminder", c.tool, got)
		}
	}
	if res := call("agent_message_send", map[string]any{"to": "s_x", "body": "hi"}); !res.IsError {
		t.Fatalf("the send error should stay an error: %+v", res)
	}

	// A failed announce does not count.
	if res := call("agent_announce", map[string]any{"task": "bad"}); !res.IsError || !hasReminder(res) {
		t.Fatalf("failed announce: reminder %v, error %v", hasReminder(res), res.IsError)
	}
	// The announce that works has no reminder, and neither does anything after it.
	if res := call("agent_announce", map[string]any{"task": "fixing the login bug"}); res.IsError || hasReminder(res) {
		t.Fatalf("good announce: %+v", res)
	}
	for _, tool := range []string{"agent_sessions_find", "agent_machines_find", "agent_messages_find"} {
		if res := call(tool, nil); hasReminder(res) {
			t.Errorf("%s after announce still has the reminder", tool)
		}
	}
	if res := call("agent_message_send", map[string]any{"to": "s_x", "body": "hi"}); hasReminder(res) {
		t.Error("an error result after announce still has the reminder")
	}
}

// A session that announced before this MCP process started gets no reminder:
// the daemon remembers the announce and says so in its answer to hello. That is
// what a session sees after `agent-net mcp` switches to a new binary, or after
// the daemon restarts while the session stays.
func TestAnnouncedSessionHasNoReminderAfterRestart(t *testing.T) {
	t.Setenv("AGENT_NET_WORKER", "")
	ctx := context.Background()
	server := func(announced bool) *mcp.ClientSession {
		t.Helper()
		// A unix socket path has a short limit, and t.TempDir may sit under a
		// long GOTMPDIR in a worker sandbox.
		dir, err := os.MkdirTemp("", "s")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(dir) })
		socket := dir + "/d.sock"
		fake := newSilentDaemon(t, socket)
		if announced {
			fake.helloResult = `{"node_id":"n_test","session_id":"s_test","version":"v-test","announced":true}`
		}
		fake.answerNow()
		d := NewDaemon(socket, map[string]any{"client": "mcp", "harness": "claude", "native_id": "n_test"})
		t.Cleanup(d.Close)
		if _, err := d.conn(ctx); err != nil {
			t.Fatal(err)
		}
		st, ct := mcp.NewInMemoryTransports()
		ss, err := newServer(d.Call, "v-test", Instructions, d.announced).Connect(ctx, st, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ss.Close() })
		cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cs.Close() })
		return cs
	}
	find := func(cs *mcp.ClientSession) *mcp.CallToolResult {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "agent_sessions_find", Arguments: map[string]any{}})
		if err != nil || res.IsError {
			t.Fatalf("agent_sessions_find: %v %+v", err, res)
		}
		return res
	}
	if hasReminder(find(server(true))) {
		t.Error("an announced session still got the reminder after the server restarted")
	}
	if !hasReminder(find(server(false))) {
		t.Error("a session that never announced lost its reminder")
	}
}

// A server that serves several threads (Codex, agy) keeps the state per
// thread: one conversation that announced does not silence the reminder in
// another that has not.
func TestReminderIsPerThread(t *testing.T) {
	t.Setenv("AGENT_NET_WORKER", "")
	ctx := context.Background()
	srv := newServer(func(context.Context, string, any) (json.RawMessage, error) {
		return json.RawMessage(`{}`), nil
	}, "", Instructions, newAnnounceState())
	srv.AddReceivingMiddleware(metadataThread("threadId"))
	st, ct := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	call := func(thread, tool string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Meta: mcp.Meta{"threadId": thread}, Name: tool, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if !hasReminder(call("t1", "agent_machines_find", nil)) {
		t.Fatal("the first thread got no reminder")
	}
	if res := call("t1", "agent_announce", map[string]any{"task": "x"}); hasReminder(res) {
		t.Fatal("the announce result has the reminder")
	}
	if hasReminder(call("t1", "agent_machines_find", nil)) {
		t.Error("the announced thread still got the reminder")
	}
	if !hasReminder(call("t2", "agent_machines_find", nil)) {
		t.Error("a thread that never announced lost its reminder")
	}
}

// Each server has its own state: a new session starts without having announced.
func TestReminderIsPerServer(t *testing.T) {
	fn := func(ctx context.Context, method string, params any) (json.RawMessage, error) {
		return json.RawMessage(`{}`), nil
	}
	a, b := connect(t, fn), connect(t, fn)
	ctx := context.Background()
	if _, err := a.CallTool(ctx, &mcp.CallToolParams{Name: "agent_announce", Arguments: map[string]any{"task": "x"}}); err != nil {
		t.Fatal(err)
	}
	res, err := b.CallTool(ctx, &mcp.CallToolParams{Name: "agent_sessions_find"})
	if err != nil || !hasReminder(res) {
		t.Fatalf("second server: %v %+v", err, res)
	}
}

// The daemon's announce answer is a protocol.Profile: it always carries
// "function" (from the project's AGENTS.md) and may leave out empty expertise.
// The catalog output schema must accept that real shape.
func TestAnnounceResultMatchesCatalogSchema(t *testing.T) {
	for _, tc := range []struct {
		name    string
		profile protocol.Profile
	}{
		{"with expertise", protocol.Profile{Name: "me", Function: "housing work", Project: "housing",
			Capabilities: []string{"go"}, Task: "fix the bug", Expertise: "Go and the housing API"}},
		{"without expertise", protocol.Profile{Name: "me", Function: "housing work", Project: "housing",
			Capabilities: []string{}, Task: "fix the bug"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, _ := json.Marshal(tc.profile)
			cs := connect(t, func(_ context.Context, method string, _ any) (json.RawMessage, error) {
				if method == "announce" {
					return raw, nil
				}
				return json.RawMessage(`{}`), nil
			})
			res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "agent_announce",
				Arguments: map[string]any{"task": "fix the bug"}})
			if err != nil || res.IsError {
				t.Fatalf("agent_announce: %v %+v", err, res)
			}
			out, _ := res.StructuredContent.(map[string]any)
			profile, _ := out["profile"].(map[string]any)
			if profile["function"] != "housing work" {
				t.Fatalf("profile.function = %v, want housing work", profile["function"])
			}
		})
	}
}

// The waiting question is an optional announce parameter (decision 0016).
// The daemon reads the short string form as an input question.
func TestAnnouncePassesTheWaitingQuestion(t *testing.T) {
	var got protocol.ProfileAnnounce
	cs := connect(t, func(ctx context.Context, method string, params any) (json.RawMessage, error) {
		if method == "announce" {
			raw, _ := json.Marshal(params)
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Errorf("params: %v", err)
			}
		}
		return json.RawMessage(`{"ok":true}`), nil
	})
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "agent_announce", Arguments: map[string]any{
		"task": "deploy", "waiting": "Merge tenebrae-nexus/truenas-stacks #817?"}})
	if err != nil || res.IsError {
		t.Fatalf("announce: %v %+v", err, res)
	}
	if got.Waiting == nil || got.Waiting.Kind != protocol.WaitingInput || got.Waiting.Text != "Merge tenebrae-nexus/truenas-stacks #817?" {
		t.Fatalf("waiting not passed: %+v", got.Waiting)
	}
}

func TestAnnounceRuleInInstructionsAndToolDescription(t *testing.T) {
	t.Setenv("AGENT_NET_WORKER", "")
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	ss, err := New(func(context.Context, string, any) (json.RawMessage, error) { return nil, nil }, "").Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	ins := cs.InitializeResult().Instructions
	for _, want := range []string{"agent_announce", "start of every session", "before other work", "whenever your task changes", "AGENTS.md"} {
		if !strings.Contains(ins, want) {
			t.Errorf("server instructions miss %q: %s", want, ins)
		}
	}
	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range tools.Tools {
		if tl.Name != "agent_announce" {
			continue
		}
		if tl.Description != redesignedCatalogTool("agent_announce").Description {
			t.Errorf("agent_announce description differs from catalog: %s", tl.Description)
		}
		b, _ := json.Marshal(tl.InputSchema)
		var schema struct {
			Required []string `json:"required"`
		}
		json.Unmarshal(b, &schema)
		if len(schema.Required) != 1 || schema.Required[0] != "task" {
			t.Errorf("only task is required, schema says %v", schema.Required)
		}
		return
	}
	t.Fatal("no agent_announce tool")
}

// A session cannot rename itself (decision 0033): agent_announce has no name
// parameter and its description does not mention one.
func TestAnnounceHasNoNameParameter(t *testing.T) {
	t.Setenv("AGENT_NET_WORKER", "")
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	ss, err := New(func(context.Context, string, any) (json.RawMessage, error) { return nil, nil }, "").Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range tools.Tools {
		if tl.Name != "agent_announce" {
			continue
		}
		b, _ := json.Marshal(tl.InputSchema)
		var schema struct {
			Properties map[string]any `json:"properties"`
		}
		if json.Unmarshal(b, &schema) != nil {
			t.Fatalf("schema: %s", b)
		}
		if _, ok := schema.Properties["name"]; ok {
			t.Errorf("agent_announce still takes a name: %s", b)
		}
		for _, word := range []string{"rename", "name unless"} {
			if strings.Contains(tl.Description, word) {
				t.Errorf("agent_announce description still mentions %q: %s", word, tl.Description)
			}
		}
		return
	}
	t.Fatal("no agent_announce tool")
}
