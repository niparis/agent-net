package daemon

import (
	"context"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// setCTOCharter sets the CTO's Agent charter, the agent-level text the CTO's
// start text carries. The CTO's Agent is "cto".
func setCTOCharter(t *testing.T, g *testGateway, value string) {
	t.Helper()
	waitGraphCutover(t, g)
	q := protocol.CharterSetRequest{Level: "agent", Node: "cto", Attr: "accepts", Value: value}
	if err := g.gw.Store().SetLevelCharter(q, "owner", false); err != nil {
		t.Fatal(err)
	}
}

// A new CTO conversation reads its Agent's charter from the gateway's context,
// as every other session does. Claude and Codex take the launch system prompt,
// and a harness with a fixed prompt takes the first turn.
func TestCTOStartTextCarriesItsAgentCharter(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	n := startWorkerNode(t, g, shortSet, nil)
	ctx := context.Background()
	if err := n.d.registerCTOSession(ctx); err != nil {
		t.Fatal(err)
	}
	setCTOCharter(t, g, "bug reports from the owner's agents")
	for name, got := range map[string]string{"system prompt": n.d.ctoSystemPrompt(ctx), "first turn": n.d.ctoFirstTurn(ctx, "hello")} {
		if !strings.Contains(got, "accepts: bug reports from the owner's agents") {
			t.Errorf("%s lacks the CTO's agent charter: %q", name, got)
		}
	}
}

// Standing orders are no longer part of the CTO's start text. The CTO reads
// them with cto_standing_orders when it needs them.
func TestCTOStartTextLeavesOutStandingOrders(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	n := startWorkerNode(t, g, shortSet, nil)
	ctx := context.Background()
	if err := n.d.registerCTOSession(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := g.gw.Store().SaveStandingOrder(protocol.StandingOrdersRequest{Text: "Do what the owner says.", Source: protocol.StandingSourceOwner}); err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]string{"system prompt": n.d.ctoSystemPrompt(ctx), "first turn": n.d.ctoFirstTurn(ctx, "hello")} {
		if strings.Contains(got, "Do what the owner says.") {
			t.Errorf("%s carries the standing orders: %q", name, got)
		}
	}
}
