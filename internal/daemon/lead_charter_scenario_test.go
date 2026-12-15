package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/niparis/agent-net/internal/mcpserver"
)

func leadCharterMCP(t *testing.T, f leadCharterFixture, native, cwd string) *mcp.ClientSession {
	t.Helper()
	md := mcpserver.NewDaemon(f.w.sock, map[string]any{"client": "pi", "harness": "pi", "native_id": native, "cwd": cwd, "status": "idle"})
	t.Cleanup(md.Close)
	return leadCharterMCPConnect(t, mcpserver.New(md.Call, "proof"))
}

func leadCharterMCPConnect(t *testing.T, server *mcp.Server) *mcp.ClientSession {
	t.Helper()
	st, ct := mcp.NewInMemoryTransports()
	s, err := server.Connect(context.Background(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	c, err := mcp.NewClient(&mcp.Implementation{Name: "charter-proof"}, nil).Connect(context.Background(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func leadCharterCall(t *testing.T, client *mcp.ClientSession, step, tool string, args map[string]any, wantError bool) string {
	t.Helper()
	res, err := client.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", step, err)
	}
	if res.IsError != wantError {
		t.Fatalf("%s: error=%v result=%+v", step, res.IsError, res)
	}
	data, err := json.Marshal(res.Content)
	if err != nil {
		t.Fatal(err)
	}
	frame := string(data)
	t.Logf("STEP %s: %s %s\nFRAME %s\nERROR %v", step, tool, mustScenarioJSON(t, args), frame, res.IsError)
	return frame
}

func mustScenarioJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestLeadCharterMCPScenario(t *testing.T) {
	t.Run("set_and_read", func(t *testing.T) {
		f := newLeadCharterFixture(t)
		lead := leadCharterMCP(t, f, "charter-lead", "/w/charter-lead")
		args := map[string]any{"node": "charter-member", "attr": "accepts", "value": "Review changes."}
		if frame := leadCharterCall(t, lead, "set", "agent_charter_set", args, false); !strings.Contains(frame, "ok") {
			t.Fatalf("set frame: %s", frame)
		}
		frame := leadCharterCall(t, lead, "read", "agent_graph_read", map[string]any{"ref": map[string]any{"kind": "agent", "id": "charter-member"}}, false)
		if !strings.Contains(frame, "Review changes.") {
			t.Fatalf("read frame: %s", frame)
		}
	})
	t.Run("undo", func(t *testing.T) {
		f := newLeadCharterFixture(t)
		ctx := context.Background()
		if err := f.w.d.registerCTOSession(ctx); err != nil {
			t.Fatal(err)
		}
		lead := leadCharterMCP(t, f, "charter-lead", "/w/charter-lead")
		leadCharterCall(t, lead, "prepare", "agent_charter_set", map[string]any{"node": "charter-member", "attr": "accepts", "value": "Review changes."}, false)
		cto := leadCharterMCPConnect(t, mcpserver.NewCTO(func(ctx context.Context, name string, params any) (json.RawMessage, error) {
			raw, err := json.Marshal(params)
			if err != nil {
				return nil, err
			}
			out, err := f.w.d.runCTOToolRaw(ctx, name, raw)
			if err != nil {
				return nil, err
			}
			return json.Marshal(out)
		}, "proof"))
		leadCharterCall(t, cto, "undo", "graph_change", map[string]any{"action": "undo"}, false)
		frame := leadCharterCall(t, lead, "read_after_undo", "agent_graph_read", map[string]any{"ref": map[string]any{"kind": "agent", "id": "charter-member"}}, false)
		if strings.Contains(frame, "Review changes.") {
			t.Fatalf("undo frame: %s", frame)
		}
	})
	t.Run("non_lead_refused", func(t *testing.T) {
		f := newLeadCharterFixture(t)
		other := leadCharterMCP(t, f, "charter-other", "/w/charter-other")
		frame := leadCharterCall(t, other, "refuse", "agent_charter_set", map[string]any{"node": "charter-member", "attr": "accepts", "value": "Review changes."}, true)
		if !strings.Contains(frame, "direct lead") {
			t.Fatalf("refusal frame: %s", frame)
		}
	})
}
