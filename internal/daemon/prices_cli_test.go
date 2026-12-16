package daemon

import (
	"encoding/json"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// `agent-net prices` asks the daemon for the prices view of machines_find as a
// command-line client, which has no bound session, so the daemon must let that
// read through to the gateway.
func TestCLIReadsPrices(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	n := startNode(t, g, nodeOpts{})
	cli := cliClient(t, n)
	raw, err := cli.call("machines_find", protocol.MachinesFindRequest{Include: []string{"prices"}})
	if err != nil {
		t.Fatalf("machines_find prices as a cli client: %v", err)
	}
	var page protocol.MachinesPage
	if err := json.Unmarshal(raw, &page); err != nil {
		t.Fatal(err)
	}
	if page.Prices == nil {
		t.Fatalf("the answer has no prices view: %s", raw)
	}
	if len(page.Prices.Machines) != 1 || page.Prices.Machines[0].ID != n.d.NodeID() {
		t.Fatalf("prices machines = %+v, want this node %s", page.Prices.Machines, n.d.NodeID())
	}
}
