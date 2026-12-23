package daemon

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/niparis/agent-net/internal/mcpserver"
)

// agentToolClient serves the agent MCP tools, agent_message_send among them,
// bound to a session on n. The tool sends the same local "send" frame a real
// agent session uses, so a role address is resolved on the way to the gateway.
func agentToolClient(t *testing.T, n *node, nativeID, cwd string) *mcp.ClientSession {
	t.Helper()
	md := mcpserver.NewDaemon(n.sock, map[string]any{"client": "pi", "harness": "pi", "native_id": nativeID, "cwd": cwd, "status": "idle"})
	t.Cleanup(md.Close)
	ctx, cancel := context.WithTimeout(context.Background(), scaled(20*time.Second))
	t.Cleanup(cancel)
	st, ct := mcp.NewInMemoryTransports()
	server, err := mcpserver.New(md.Call, "").Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.Close() })
	client, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	return client
}

// The owner's message to "cto" reaches the registered CTO session, and so
// does a plain member session's new message to the same address.
func TestSendToCTOAddressReachesTheCTO(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{cmdline: "pi"})
	eventually(t, "owner session", func() bool { return n.d.ownerSessionID() != "" })
	if err := n.d.registerCTOSession(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctoID := n.d.ctoSessionID()
	if ctoID == "" {
		t.Fatal("no CTO session registered")
	}

	cli := cliClient(t, n)
	raw, err := cli.call("owner_send", map[string]any{"to": "cto", "body": "from the owner"})
	if err != nil {
		t.Fatalf("owner send to cto: %v", err)
	}
	if m := sendResult(t, raw); m.To != ctoID || m.Body != "from the owner" {
		t.Fatalf("owner message went to %+v, want the CTO session %s", m, ctoID)
	}

	helloPi(t, n, "sender-lead", "/w/sender", true)
	client := agentToolClient(t, n, "sender", "/w/sender")
	res, err := client.CallTool(context.Background(), &mcp.CallToolParams{Name: "agent_message_send",
		Arguments: map[string]any{"to": "cto", "body": "hello CTO"}})
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatalf("agent request to cto: %+v, want it delivered to the CTO", res)
	}
	data, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var out messageReceipts
	if err := json.Unmarshal(data, &out); err != nil || len(out.Sent) != 1 || out.Sent[0].To.ID != ctoID {
		t.Fatalf("sent to cto: %s %v, want the CTO session %s", data, err, ctoID)
	}
}
