package daemon

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/niparis/agent-net/internal/mcpserver"
)

func ctoSpecFixture(spec mcpserver.CTOActionSpec) json.RawMessage {
	fields := map[string]any{spec.Field: spec.Action}
	if spec.Action == "operator" {
		fields["method"], fields["arguments"] = "difficulty_set", map[string]any{}
	}
	b, _ := json.Marshal(fields)
	return b
}

func ctoClassFixture(name string) json.RawMessage {
	if name == "cto_op" {
		return json.RawMessage(`{"method":"hidden_get","args":{}}`)
	}
	field := mcpserver.CTOActionField(name)
	if field == "" {
		return json.RawMessage(`{}`)
	}
	action := map[string]map[string]string{
		"graph_change":    {"action": "charter_set"},
		"session_change":  {"action": "rename"},
		"worker_change":   {"action": "start"},
		"answer":          {"kind": "held", "action": "a"},
		"mcp_change":      {"action": "test"},
		"settings_change": {"area": "notifications"},
		"project_change":  {"action": "add"},
	}[name]
	fields := map[string]any{}
	for k, v := range action {
		fields[k] = v
	}
	b, _ := json.Marshal(fields)
	return b
}

func TestCTOClassTableComplete(t *testing.T) {
	for _, spec := range mcpserver.CTOActionSpecs() {
		if _, err := ctoClass(spec.Tool, ctoSpecFixture(spec)); err != nil {
			t.Errorf("%s %s: %v", spec.Tool, spec.Action, err)
		}
	}

	ctx := context.Background()
	a, b := mcp.NewInMemoryTransports()
	ss, err := mcpserver.NewCTO(nil, "test").Connect(ctx, a, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, b, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	listed, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range listed.Tools {
		if mcpserver.CTOActionField(tool.Name) != "" {
			continue
		}
		if _, err := ctoClass(tool.Name, ctoClassFixture(tool.Name)); err != nil {
			t.Errorf("%s: %v", tool.Name, err)
		}
	}
}

// Talk tools run at once: none of them is an owner-only action.
func TestCTOTalkRunsAtOnce(t *testing.T) {
	for _, name := range []string{"cto_ui_show", "agent_message_send", "agent_message_reply"} {
		ran := 0
		_, err := routeCTOTool(context.Background(), name, ctoClassFixture(name), func(context.Context, ctoResolved) (any, error) { ran++; return "ok", nil })
		if err != nil || ran != 1 {
			t.Fatalf("%s: ran=%d err=%v", name, ran, err)
		}
	}
}
