package daemon

import (
	"encoding/json"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// graph_get is one read through the gateway: the daemon adds nothing and
// changes nothing.
func TestGraphGetReadsTheGatewayGraph(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{})
	eventually(t, "connected", func() bool { return n.d.Connected() })
	st := g.gw.Store()
	if _, err := st.AddProjects(n.d.cfg.NodeID, protocol.ProjectAdd{Projects: []protocol.ProjectEntry{
		{Name: "cogforge", Path: "/w/cogforge"},
		{Name: "tenebrae", Path: "/w/tenebrae"},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddNode("trading-architect", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetCharter("cogforge", "purpose", "Generic API", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetEdge(protocol.Edge{From: "trading-architect", To: "cogforge", Kind: "deploys"}, "owner"); err != nil {
		t.Fatal(err)
	}

	cli := cliClient(t, n)
	var view protocol.Graph
	if err := json.Unmarshal(cli.mustCall("graph_get", map[string]any{}), &view); err != nil {
		t.Fatal(err)
	}
	if len(view.Nodes) != 3 || len(view.Edges) != 1 {
		t.Fatalf("graph through the daemon: %#v", view)
	}
	found := false
	for _, node := range view.Nodes {
		if node.Name == "cogforge" && node.Charter.Purpose == "Generic API" && len(node.Locations) == 1 && node.Locations[0].Path == "/w/cogforge" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no cogforge charter: %#v", view.Nodes)
	}
	var all protocol.Graph
	if err := json.Unmarshal(cli.mustCall("graph_get", map[string]any{"all": true}), &all); err != nil {
		t.Fatal(err)
	}
	if len(all.Nodes) != 3 {
		t.Fatalf("all graph through the daemon: %#v", all)
	}
}

// graph_view was the TUI's map read. The Graph tab is gone, so the daemon no
// longer serves it.
func TestGraphViewOperatorIsRetired(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{})
	eventually(t, "connected", func() bool { return n.d.Connected() })
	cli := cliClient(t, n)
	if _, err := cli.call("graph_view", protocol.QueryGraph{}); err == nil {
		t.Fatal("the daemon still serves graph_view")
	}
}
