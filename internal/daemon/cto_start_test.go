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

// A new CTO conversation reads the owner's standing orders and the pointer to
// the latest handover note in its start text, after its charter. A gateway
// with no orders and no handover shows neither.
func TestCTOStartTextCarriesStandingOrdersAndHandover(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	n := startWorkerNode(t, g, shortSet, nil)
	ctx := context.Background()
	if err := n.d.registerCTOSession(ctx); err != nil {
		t.Fatal(err)
	}
	setCTOCharter(t, g, "bug reports from the owner's agents")
	for _, text := range []string{"reply in French", "keep workers small"} {
		if _, err := g.gw.Store().SaveStandingOrder(protocol.StandingOrdersRequest{Text: text, Source: protocol.StandingSourceOwner}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := n.d.st.db.Exec(`UPDATE cto SET handover_note=? WHERE id=1`, "handover-2026-12-12"); err != nil {
		t.Fatal(err)
	}
	pointer := protocol.HandoverPointer("handover-2026-12-12")
	for name, got := range map[string]string{"system prompt": n.d.ctoSystemPrompt(ctx), "first turn": n.d.ctoFirstTurn(ctx, "hello")} {
		charter := strings.Index(got, "accepts: bug reports from the owner's agents")
		orders := strings.Index(got, "- keep workers small")
		handover := strings.Index(got, pointer)
		if charter < 0 || orders < 0 || handover < 0 {
			t.Errorf("%s lacks the charter, the standing orders or the handover pointer: %q", name, got)
			continue
		}
		if !(charter < orders && orders < handover) {
			t.Errorf("%s is out of order, want charter, standing orders, handover: %q", name, got)
		}
	}
}

// With no standing orders and no handover note, the start text has neither.
func TestCTOStartTextHasNoStandingOrdersWhenNone(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	n := startWorkerNode(t, g, shortSet, nil)
	ctx := context.Background()
	if err := n.d.registerCTOSession(ctx); err != nil {
		t.Fatal(err)
	}
	setCTOCharter(t, g, "bug reports from the owner's agents")
	for name, got := range map[string]string{"system prompt": n.d.ctoSystemPrompt(ctx), "first turn": n.d.ctoFirstTurn(ctx, "hello")} {
		if strings.Contains(got, protocol.StandingOrdersHeading) || strings.Contains(got, protocol.HandoverNoteHeading) {
			t.Errorf("%s has standing orders or a handover pointer with none saved: %q", name, got)
		}
	}
}
