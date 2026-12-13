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

// A new CTO conversation reads its charter, the titles of its notes and the
// pointer to the latest handover note, in that order. There is no standing
// orders block between them: orders live in charters now.
func TestCTOStartTextCarriesNotesAndHandover(t *testing.T) {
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
	if _, err := n.d.st.db.Exec(`UPDATE cto SET handover_note=? WHERE id=1`, "handover-2026-12-12"); err != nil {
		t.Fatal(err)
	}
	pointer := protocol.HandoverPointer("handover-2026-12-12")
	for name, got := range map[string]string{"system prompt": n.d.ctoSystemPrompt(ctx), "first turn": n.d.ctoFirstTurn(ctx, "hello")} {
		charter := strings.Index(got, "accepts: bug reports from the owner's agents")
		notes := strings.Index(got, "release-habits")
		handover := strings.Index(got, pointer)
		if charter < 0 || notes < 0 || handover < 0 {
			t.Errorf("%s lacks the charter, the notes or the handover pointer: %q", name, got)
			continue
		}
		if !(charter < notes && notes < handover) {
			t.Errorf("%s is out of order, want charter, notes, handover: %q", name, got)
		}
		if strings.Contains(got, "standing orders") {
			t.Errorf("%s still carries standing orders: %q", name, got)
		}
	}
}
