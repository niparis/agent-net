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

// A new CTO conversation reads its charter and the titles of its notes, in
// that order. There is no standing orders block between them: orders live in
// charters now.
func TestCTOStartTextCarriesCharterAndNotes(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	n := startWorkerNode(t, g, shortSet, nil)
	ctx := context.Background()
	if err := n.d.registerCTOSession(ctx); err != nil {
		t.Fatal(err)
	}
	setCTOCharter(t, g, "bug reports from the owner's agents")
	if _, err := g.gw.Store().WriteNote(n.d.ctoSessionID(), protocol.NoteWriteRequest{Name: "release-habits", Description: "how the owner ships", Body: "ship on green", Scope: "agent"}); err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]string{"system prompt": n.d.ctoSystemPrompt(ctx), "first turn": n.d.ctoFirstTurn(ctx, "hello")} {
		charter := strings.Index(got, "accepts: bug reports from the owner's agents")
		notes := strings.Index(got, "release-habits")
		if charter < 0 || notes < 0 {
			t.Errorf("%s lacks the charter or the notes: %q", name, got)
			continue
		}
		if charter > notes {
			t.Errorf("%s is out of order, want charter then notes: %q", name, got)
		}
		if strings.Contains(got, "standing orders") {
			t.Errorf("%s still carries standing orders: %q", name, got)
		}
	}
}
