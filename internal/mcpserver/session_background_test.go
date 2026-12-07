package mcpserver

import (
	"encoding/json"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// The output schema must name background_task. Output is pruned to the schema,
// so a field it does not name never reaches the agent or the CTO.
func TestSessionsFindKeepsBackgroundTask(t *testing.T) {
	page := protocol.SessionsPage{Total: 1, Items: []protocol.SessionRow{{ID: "s_1", Name: "build", Kind: "agent", Machine: "mac", Project: "app", Harness: "claude", Model: "claude-sonnet-5-5", Online: true, Status: "idle", Task: "", LastSeen: "2026-12-07T00:00:00Z", BackgroundTask: true}}}
	res, err := catalogResult("agent_sessions_find", page)
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("result is an error: %+v", res.Content)
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Items) != 1 {
		t.Fatalf("items %v", out.Items)
	}
	if got := out.Items[0]["background_task"]; got != true {
		t.Fatalf("background_task = %v, want true; row %v", got, out.Items[0])
	}
	if got := out.Items[0]["status"]; got != "idle" {
		t.Fatalf("status = %v, want idle", got)
	}
}
