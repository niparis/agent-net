package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/mcpserver"
	"github.com/niparis/agent-net/internal/protocol"
)

// The CTO starts and stops a worker through the shared agent tools, and the
// worker records the CTO as its caller.
func TestCTOWorkerStartAndStopThroughSharedTools(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	w.register(t, newRepo(t, "shop"))
	ctx := context.Background()
	score := 51.0
	w.cli.mustCall(protocol.OpScoresSet, protocol.ScoreSetRequest{Model: "fake/m1", Score: &score})
	w.cli.mustCall(protocol.OpWorkerProvidersSet, protocol.WorkerProviders{Providers: []string{"fake"}})
	w.cli.mustCall(protocol.OpWorkerProfileAdd, protocol.WorkerProfileRequest{Harness: "opencode", Model: "fake/m1"})
	if err := w.d.registerCTOSession(ctx); err != nil {
		t.Fatal(err)
	}
	ctoID := w.d.ctoSessionID()
	if ctoID == "" {
		t.Fatal("the CTO has no network session")
	}

	start, _ := json.Marshal(map[string]any{"project": "shop", "problem": "the badge shows the wrong count",
		"done": []string{"the badge shows three"}, "isolation": "none", "task": "test"})
	answer, err := w.d.runCTOToolRaw(ctx, "agent_worker_start", start)
	if err != nil {
		t.Fatal(err)
	}
	res, ok := answer.(*protocol.WorkerStartResult)
	if !ok || res.SessionID == "" {
		t.Fatalf("start answer: %#v", answer)
	}

	var owner string
	eventually(t, "the worker's caller is the CTO", func() bool {
		for _, view := range w.workers(t) {
			if view.SessionID == res.SessionID {
				owner = view.Owner
				return true
			}
		}
		return false
	})
	if owner != ctoID {
		t.Fatalf("worker caller = %q, want the CTO %q", owner, ctoID)
	}

	stop, _ := json.Marshal(map[string]any{"session": res.SessionID})
	if _, err := w.d.runCTOTool(ctx, "agent_worker_stop", stop); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the worker is stopped", func() bool {
		for _, view := range w.workers(t) {
			if view.SessionID == res.SessionID {
				return false
			}
		}
		return true
	})
	lines := ctoTimelineActions(t, w.cli)
	if len(lines) == 0 || !strings.Contains(lines[len(lines)-1], "worker stopped: "+res.SessionID) {
		t.Fatalf("the CTO timeline does not show the stop: %v", lines)
	}
}

// The duplicate CTO tool is gone from the catalog and refused on the channel.
func TestCTOWorkerChangeIsGone(t *testing.T) {
	t.Parallel()
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	ctx := context.Background()
	for _, name := range mcpserver.CTOToolNames() {
		if name == "worker_change" {
			t.Fatal("the CTO still lists worker_change")
		}
	}
	if _, err := w.d.runCTOToolRaw(ctx, "worker_change", json.RawMessage(`{"action":"stop","session":"s_1"}`)); err == nil {
		t.Fatal("the CTO channel ran a deleted worker_change")
	}
}

// The plain start tool takes no selection fields, even at the daemon layer: a
// model sent to agent_worker_start is refused and points at the override tool
// instead of slipping past the owner words check.
func TestCTOWorkerStartRefusesSelectionFields(t *testing.T) {
	_, w, _, _ := overrideNodeWith(t, shortSet, nil)
	ctx := context.Background()
	if err := w.d.registerCTOSession(ctx); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"project": "shop", "problem": "the badge shows the wrong count",
		"done": []string{"the badge shows three"}, "isolation": "none", "model": "fake/m2", "task": "test"}
	raw, _ := json.Marshal(args)
	answer, err := w.d.runCTOToolRaw(ctx, "agent_worker_start", raw)
	if err == nil || !strings.Contains(err.Error(), "agent_worker_start_override") {
		t.Fatalf("agent_worker_start with a model: answer %#v, %v", answer, err)
	}
}

// The CTO's exceptional worker route keeps the owner words check: a named
// model is refused without the owner's quote and starts with it.
func TestCTOWorkerOverrideNeedsTheOwnersWords(t *testing.T) {
	_, w, _, _ := overrideNodeWith(t, shortSet, nil)
	ctx := context.Background()
	ctoOwnerSays(t, w.d, "please use the second model for this one")

	args := map[string]any{"project": "shop", "problem": "the badge shows the wrong count",
		"done": []string{"the badge shows three"}, "isolation": "none", "model": "fake/m2", "task": "test"}
	raw, _ := json.Marshal(args)
	if _, err := w.d.runCTOToolRaw(ctx, "agent_worker_start_override", raw); err == nil || err.Error() != protocol.OverrideNeedsOwner {
		t.Fatalf("a named model without the owner's words: %v", err)
	}

	args["owner_words"] = "use the second model for this"
	raw, _ = json.Marshal(args)
	answer, err := w.d.runCTOToolRaw(ctx, "agent_worker_start_override", raw)
	if err != nil {
		t.Fatal(err)
	}
	res, ok := answer.(*protocol.WorkerStartResult)
	if !ok || res.SessionID == "" || res.Model != "fake/m2" {
		t.Fatalf("start answer: %#v", answer)
	}
	if res.SelectionPath != protocol.SelectionOwnerWords {
		t.Fatalf("selection path = %q", res.SelectionPath)
	}
}
