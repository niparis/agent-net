package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/niparis/agent-net/internal/protocol"
)

func TestCTOCharterSetWithLevel(t *testing.T) {
	cs := ctoTestSession(t)
	for _, level := range []string{"repo", "agent"} {
		out, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "graph_change", Arguments: map[string]any{"action": "charter_set", "level": level, "node": "demo", "attr": "rules", "value": "plain English"}})
		if err != nil || out.IsError {
			t.Fatalf("%s: %+v %v", level, out, err)
		}
	}
}

func TestGraphReadCarriesEffectiveCharter(t *testing.T) {
	nodes := roGraphNodes([]protocol.PublicGraphNode{{Charter: &protocol.Charter{Rules: "plain text", Escalate: "repo lead"}}})
	raw, _ := json.Marshal(nodes)
	if !strings.Contains(string(raw), `"rules":"plain text"`) || !strings.Contains(string(raw), `"escalate":"repo lead"`) {
		t.Fatalf("lost effective charter: %s", raw)
	}
	if strings.Contains(string(raw), `"sources"`) {
		t.Fatalf("graph read still carries provenance: %s", raw)
	}
}
