package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestWorkersFindConciseLargeAssessment(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	large := strings.Repeat("x", 4*1024*1024)
	worker, err := g.gw.Store().UpsertSession(w.d.NodeID(), protocol.SessionInfo{Harness: "codex", NativeID: "size-worker", Worker: &protocol.WorkerInfo{ID: "w_size", Owner: w.ownerID(), Project: "alpha", StartedAt: 1, Assessment: &protocol.WorkerAssessment{PickerNote: large, Reasons: map[string]string{"scope": large}}}})
	if err != nil {
		t.Fatal(err)
	}
	// This is the upstream response the worker view must fit through the link.
	raw, err := w.d.call(context.Background(), "query.agents", protocol.QueryAgents{WorkerRead: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("gateway response: %d bytes", len(raw))
	if len(raw) >= 64*1024 {
		t.Fatalf("gateway response = %d bytes", len(raw))
	}
	out, err := w.d.runCTOToolRaw(context.Background(), "agent_workers_find", json.RawMessage(`{"project":"alpha","started_by":"anyone","state":"any","limit":3}`))
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(b) >= 64*1024 {
		t.Fatalf("worker answer = %d bytes", len(b))
	}
	var result struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	if err := json.Unmarshal(b, &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Items) != 1 || result.Items[0].ID != worker {
		t.Fatalf("worker missing from answer: %s", b)
	}
}
