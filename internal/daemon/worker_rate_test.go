package daemon

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// The owner at the keyboard can report a defect found later from the TUI's
// owner path. It is one operator call and reaches the gateway as the owner
// session, not as a score.
func TestWorkerDefectOwnerPath(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	owner := w.ownerID()
	node := w.d.NodeID()
	wid, err := g.gw.Store().UpsertSession(node, protocol.SessionInfo{Harness: "opencode", NativeID: "w",
		Model: "fake/m1", Worker: &protocol.WorkerInfo{ID: "w_1", Owner: owner, DifficultyAsked: "hard", DifficultyUsed: "hard"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.gw.Store().RecordWorkerRun(protocol.WorkerRun{NodeID: node, SessionID: wid, Harness: "opencode",
		Model: "fake/m1", Outcome: protocol.OutcomeComplete, EndedAt: time.Now().Unix(), Caller: owner, Difficulty: "hard"}); err != nil {
		t.Fatal(err)
	}
	raw, err := w.cli.call(protocol.OpWorkerDefect, protocol.DefectRequest{Worker: wid, Severity: 3, Note: "the old path stayed in the merge"})
	if err != nil {
		t.Fatal(err)
	}
	var out protocol.RateResult
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if !out.Accepted || out.Kind != protocol.RateKindDefectLater || out.Worker != wid || out.Severity != 3 {
		t.Fatalf("owner defect: %+v", out)
	}
}
