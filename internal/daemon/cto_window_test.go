package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func ctoGraphArgs(action, args string) json.RawMessage {
	if args == "" || args == "{}" {
		return json.RawMessage(`{"action":"` + action + `"}`)
	}
	return json.RawMessage(`{"action":"` + action + `",` + strings.TrimPrefix(args, "{"))
}

func TestCTOGraphAuthority(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{})
	cli := cliClient(t, n)
	ctx := context.Background()
	cli.mustCall("node_add", map[string]string{"name": "first"})
	cli.mustCall("node_add", map[string]string{"name": "second"})
	cli.mustCall("node_add", map[string]string{"name": "third"})
	if err := n.d.registerCTOSession(ctx); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ action, args string }{
		{"charter_set", `{"node":"first","attr":"purpose","value":"Sells things."}`},
		{"charter_set", `{"node":"first","attr":"refuses","value":"deployments"}`},
		{"edge_set", `{"from":"first","to":"second","kind":"depends","rule":"auto"}`},
	} {
		got, err := n.d.runCTOToolRaw(ctx, "graph_change", ctoGraphArgs(tc.action, tc.args))
		if err != nil {
			t.Fatalf("%s: %v", tc.action, err)
		}
		assertCTOImmediate(t, got)
	}
	if _, err := n.d.runCTOToolRaw(ctx, "graph_change", ctoGraphArgs("node_remove", `{"name":"third"}`)); err == nil || !strings.Contains(err.Error(), "needs the owner's approval") {
		t.Fatalf("node removal bypassed the owner's words: %v", err)
	}
}

func TestCTOToolsRunAtOnce(t *testing.T) {
	cases := map[string]json.RawMessage{
		"graph_change":      json.RawMessage(`{"action":"charter_set","node":"first","attr":"purpose","value":"x"}`),
		"session_change":    json.RawMessage(`{"action":"rename","session_id":"s","name":"n"}`),
		"agent_worker_stop": json.RawMessage(`{"session":"s"}`),
		"mcp_change":        json.RawMessage(`{"action":"test","name":"n"}`),
		"mcp_call":          json.RawMessage(`{"server":"s","tool":"t"}`),
		"settings_change":   json.RawMessage(`{"area":"notifications","disabled":true}`),
		"project_change":    json.RawMessage(`{"action":"remove","name":"p"}`),
		"cto_new":           json.RawMessage(`{}`),
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			ran := false
			_, err := routeCTOTool(context.Background(), name, args, func(context.Context, ctoResolved) (any, error) { ran = true; return nil, nil })
			if err != nil || !ran {
				t.Fatalf("non graph %s ran=%v err=%v", name, ran, err)
			}
		})
	}
}

func TestCTOGraphMovedNodeRule(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{})
	ctx := context.Background()
	if _, err := g.gw.Store().UpsertSession(n.d.cfg.NodeID, protocol.SessionInfo{Harness: "pi", NativeID: "alpha", Repo: protocol.RepoInfo{Project: "alpha", Root: "/work/alpha"}}); err != nil {
		t.Fatal(err)
	}
	if err := n.d.registerCTOSession(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := n.d.runCTOToolRaw(ctx, "graph_change", ctoGraphArgs("settings_set", `{"node":"alpha","setting":"tests_before_merge","value":"suite-new-tests"}`))
	if err != nil {
		t.Fatal(err)
	}
	assertCTOImmediate(t, got)
	if _, err = g.gw.Store().UpsertSession(n.d.cfg.NodeID, protocol.SessionInfo{Harness: "pi", NativeID: "component", Repo: protocol.RepoInfo{Project: "component", Root: "/work/component"}}); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"deploys", "merges"} {
		args := `{"from":"alpha","to":"component","kind":"` + kind + `"}`
		got, err := n.d.runCTOToolRaw(ctx, "graph_change", ctoGraphArgs("edge_set", args))
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		assertCTOImmediate(t, got)
	}
}
