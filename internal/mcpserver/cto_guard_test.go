package mcpserver

import (
	"context"
	"encoding/json"
	"slices"
	"sort"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Guard for tier 3 #15: the CTO's session is served the RoleCTO tool set. An op
// only the CTO may call runs in the CTO's server. An ordinary agent is not
// offered it, and its call is refused in its own server, so it never reaches
// the daemon.
func TestCTOGuardCTOGetsItsToolSetAndAgentsCannotCallIt(t *testing.T) {
	t.Setenv("AGENT_NET_WORKER", "")
	ctx := context.Background()
	const op = "graph_change"
	args := map[string]any{"action": "charter_set", "level": "global", "node": "demo", "attr": "rules", "value": "plain English"}

	var ctoMu sync.Mutex
	var ctoCalls []map[string]any
	cto := ctoOpTestSession(t, json.RawMessage(`{"ok":true}`), &ctoCalls, &ctoMu)

	var agentMu sync.Mutex
	var agentCalls []string
	agent := connect(t, func(_ context.Context, method string, _ any) (json.RawMessage, error) {
		agentMu.Lock()
		defer agentMu.Unlock()
		agentCalls = append(agentCalls, method)
		return json.RawMessage(`{"ok":true}`), nil
	})

	names := func(cs *mcp.ClientSession) []string {
		t.Helper()
		list, err := cs.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, tool := range list.Tools {
			out = append(out, tool.Name)
		}
		sort.Strings(out)
		return out
	}
	if got, want := names(cto), CTOToolNames(); !slices.Equal(got, want) {
		t.Fatalf("the CTO is served %v, want the CTO role set %v", got, want)
	}
	if slices.Contains(names(agent), op) {
		t.Fatalf("an ordinary agent is offered %s", op)
	}

	res, err := cto.CallTool(ctx, &mcp.CallToolParams{Name: op, Arguments: args})
	if err != nil || res.IsError {
		t.Fatalf("the CTO's %s: %+v %v", op, res, err)
	}
	ctoMu.Lock()
	ranForCTO := len(ctoCalls) == 1 && ctoCalls[0]["method"] == op
	ctoMu.Unlock()
	if !ranForCTO {
		t.Fatalf("the CTO's %s did not reach the daemon: %+v", op, ctoCalls)
	}

	res, err = agent.CallTool(ctx, &mcp.CallToolParams{Name: op, Arguments: args})
	if err == nil && !res.IsError {
		t.Fatalf("an ordinary agent's %s ran: %+v", op, res)
	}
	agentMu.Lock()
	defer agentMu.Unlock()
	if slices.Contains(agentCalls, op) {
		t.Fatalf("an ordinary agent's %s reached the daemon: %v", op, agentCalls)
	}
}
