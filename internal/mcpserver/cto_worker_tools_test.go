package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/toolcatalog"
)

func catalogOutputSchema(t *testing.T, name string) *jsonschema.Resolved {
	t.Helper()
	for _, entry := range toolcatalog.Tools {
		if entry.Name != name {
			continue
		}
		var schema jsonschema.Schema
		if err := json.Unmarshal(entry.OutputSchema, &schema); err != nil {
			t.Fatal(err)
		}
		resolved, err := schema.Resolve(nil)
		if err != nil {
			t.Fatal(err)
		}
		return resolved
	}
	t.Fatalf("missing catalog tool %s", name)
	return nil
}

// The CTO lists the shared worker tools in place of the deleted worker_change.
func TestCTOListsSharedWorkerTools(t *testing.T) {
	cs := ctoTestSession(t)
	list, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, tool := range list.Tools {
		listed[tool.Name] = true
	}
	for _, name := range []string{"agent_worker_start", "agent_worker_start_override", "agent_worker_stop"} {
		if !listed[name] {
			t.Errorf("the CTO does not list %s", name)
		}
	}
	if listed["worker_change"] {
		t.Error("the CTO still lists worker_change")
	}
}

// A shared worker tool's daemon answer takes the catalog's output shape through
// the CTO channel, as it does on the agent server.
func TestCTOWorkerToolResultsTakeTheCatalogShape(t *testing.T) {
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	srv := NewCTO(func(_ context.Context, method string, _ any) (json.RawMessage, error) {
		switch method {
		case "agent_worker_start", "agent_worker_start_override":
			return json.RawMessage(`{"status":"started","session_id":"s_w1","harness":"opencode","model":"fake/m1","project":"shop","hostname":"box","task":{"id":"m_1","body":"the badge is wrong"},"owner_line":"Tell your user: worker on fake/m1, difficulty normal."}`), nil
		case "agent_worker_stop":
			return json.RawMessage(`{"session":"s_w1","stopped":true}`), nil
		default:
			return json.RawMessage(`{"ok":true}`), nil
		}
	}, "test")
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

	cases := []struct {
		name string
		args map[string]any
		id   string
	}{
		{"agent_worker_start", map[string]any{"project": "shop", "problem": "the badge is wrong", "done": []string{"the badge shows three"}}, "s_w1"},
		{"agent_worker_stop", map[string]any{"worker": "s_w1"}, "s_w1"},
	}
	for _, tc := range cases {
		result, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tc.name, Arguments: tc.args})
		if err != nil || result.IsError {
			t.Fatalf("%s: %+v %v", tc.name, result, err)
		}
		raw, err := json.Marshal(result.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		var value map[string]any
		if err := json.Unmarshal(raw, &value); err != nil {
			t.Fatal(err)
		}
		worker, _ := value["worker"].(map[string]any)
		if worker == nil || worker["id"] != tc.id {
			t.Fatalf("%s output %s", tc.name, raw)
		}
		if tc.name == "agent_worker_start" && worker["task"] != "the badge is wrong" {
			t.Errorf("the task line is %v, want the brief's problem text", worker["task"])
		}
		if err := catalogOutputSchema(t, tc.name).Validate(value); err != nil {
			t.Errorf("%s output %s: %v", tc.name, raw, err)
		}
	}
}

// Every field the CTO's shared worker tools advertise decodes into the request
// the daemon handler takes. The decode is strict, so an extra field would be
// refused and a field the struct lacks would be dropped without a word.
func TestCTOWorkerToolSchemaFieldsDecode(t *testing.T) {
	requests := map[string]func() any{
		"agent_worker_start":          func() any { return &protocol.WorkerStartRequest{} },
		"agent_worker_start_override": func() any { return &protocol.WorkerStartRequest{} },
		"agent_worker_stop":           func() any { return &protocol.WorkerStopRequest{} },
	}
	for name, request := range requests {
		props := ctoSchemaProperties(t, ctoCatalogTools[name])
		fields := map[string]any{}
		for field, prop := range props {
			fields[toolcatalog.DaemonField(name, field)] = schemaPlaceholder(field, prop)
		}
		raw, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(request()); err != nil {
			t.Errorf("%s sends %s: %v", name, raw, err)
		}
	}
}
