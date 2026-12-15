package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestGraphOwnerRelay(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	n := startNodeCfg(t, g, nodeOpts{cmdline: "/usr/bin/pi", interval: time.Hour}, nil)
	agent, _ := helloPi(t, n, "graph-agent", "/w/graph", true)
	cli := cliClient(t, n)
	for _, method := range []string{"graph_get", "charter_set", "node_add", "node_remove", "edge_set", "edge_remove", "repo_create", "repo_archive", "agent_create", "agent_tombstone", "node_settings_get", "node_settings_set", "delivery_owner_set"} {
		if _, err := agent.call(method, map[string]any{}); err == nil || !strings.Contains(err.Error(), "only available to the owner") {
			t.Fatalf("%s gate: %v", method, err)
		}
	}
	cli.mustCall("node_add", map[string]any{"name": "architect"})
	cli.mustCall("charter_set", map[string]any{"node": "architect", "attr": "purpose", "value": "design"})
	var graph protocol.Graph
	if err := json.Unmarshal(cli.mustCall("graph_get", map[string]any{}), &graph); err != nil {
		t.Fatal(err)
	}
	if len(graph.Nodes) == 0 {
		t.Fatal("no nodes")
	}
	found := false
	for _, node := range graph.Nodes {
		if node.Name == "architect" && node.Charter.Purpose == "design" {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing charter: %+v", graph)
	}
	cli.mustCall("node_add", map[string]any{"name": "other"})
	edge := protocol.Edge{From: "architect", To: "other", Kind: "depends"}
	cli.mustCall("edge_set", edge)
	cli.mustCall("edge_remove", edge)
	cli.mustCall("node_remove", map[string]any{"name": "other"})
	cli.mustCall("node_remove", map[string]any{"name": "architect"})
}

func TestGraphCTOActor(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{})
	cli := cliClient(t, n)
	cli.mustCall("node_add", map[string]any{"name": "architect"})
	if _, err := n.d.call(context.Background(), "charter.set", map[string]any{"node": "architect", "attr": "purpose", "value": "design", "by": "cto"}); err != nil {
		t.Fatal(err)
	}
	var graph protocol.Graph
	if err := json.Unmarshal(cli.mustCall("graph_get", nil), &graph); err != nil {
		t.Fatal(err)
	}
	for _, node := range graph.Nodes {
		if node.Name == "architect" && node.Charter.Purpose == "design" {
			return
		}
	}
	t.Fatalf("CTO charter missing: %+v", graph)

}

func TestNodeSettingsOwnerOnly(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	n := startNodeCfg(t, g, nodeOpts{cmdline: "/usr/bin/pi"}, nil)
	agent, _ := helloPi(t, n, "settings-agent", "/w/shop", true)
	for _, method := range []string{"node_settings_get", "node_settings_set"} {
		if _, err := agent.call(method, map[string]any{}); err == nil || !strings.Contains(err.Error(), "only available to the owner") {
			t.Fatalf("%s gate: %v", method, err)
		}
	}
	cli := cliClient(t, n)
	cli.mustCall("charter_set", map[string]any{"node": "shop", "attr": "purpose", "value": "Sells things."})
	cli.mustCall("node_settings_set", map[string]any{"node": "shop", "setting": protocol.SettingTestsBeforeMerge, "value": protocol.TestsSuiteNewTests})
	var got protocol.NodeSettingsResult
	if err := json.Unmarshal(cli.mustCall("node_settings_get", map[string]any{"node": "shop"}), &got); err != nil {
		t.Fatal(err)
	}
	if got.Overrides[protocol.SettingTestsBeforeMerge] != protocol.TestsSuiteNewTests || got.Effective.TestsBeforeMerge != protocol.TestsSuiteNewTests {
		t.Fatalf("settings: %+v", got)
	}
	cli.mustCall("node_settings_set", map[string]any{"node": "shop", "setting": protocol.SettingTestsBeforeMerge, "value": ""})
	got = protocol.NodeSettingsResult{}
	json.Unmarshal(cli.mustCall("node_settings_get", map[string]any{"node": "shop"}), &got)
	if len(got.Overrides) != 0 {
		t.Fatalf("override not cleared: %+v", got.Overrides)
	}
}

func TestCharterSetResultCarriesNoAdvisories(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{})
	cli := cliClient(t, n)
	cli.mustCall("node_add", map[string]any{"name": "architect"})
	cli.mustCall("charter_set", map[string]any{"node": "architect", "attr": "purpose", "value": strings.Repeat("n", 700)})
	raw := cli.mustCall("charter_set", map[string]any{"node": "architect", "attr": "purpose", "value": strings.Repeat("n", 501)})
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got["ok"] != true {
		t.Fatalf("result = %s, want only ok", raw)
	}
}
