package daemon

import (
	"context"
	"encoding/json"
	"fmt"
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

func TestWorkersFindFullLimitOneManyLargeWorkers(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	st := g.gw.Store()
	caller, err := st.UpsertSession(w.d.NodeID(), protocol.SessionInfo{
		Harness: "claude", NativeID: "lead-native", Name: "lead",
	})
	if err != nil {
		t.Fatal(err)
	}
	largeTask := strings.Repeat("b", 200*1024)
	largeNote := strings.Repeat("n", 200*1024)
	largeReason := strings.Repeat("r", 200*1024)
	var newestUadd3, secondUadd3 string
	for i := 0; i < 24; i++ {
		project := "other"
		if i%2 == 0 {
			project = "uadd3"
		}
		started := int64(1000 + i)
		sid, err := st.UpsertSession(w.d.NodeID(), protocol.SessionInfo{
			Harness: "codex", NativeID: fmt.Sprintf("w-full-%02d", i),
			Worker: &protocol.WorkerInfo{
				ID: fmt.Sprintf("w_full_%02d", i), Owner: caller, Project: project,
				StartedAt: started, Task: largeTask, Title: fmt.Sprintf("task %02d", i),
				DifficultyUsed: "normal",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.RecordWorkerAssessment(protocol.WorkerAssessment{
			RunID: fmt.Sprintf("r_full_%02d", i), SessionID: sid, StartedAt: started, AssessedAt: started,
			Label: "normal", PickerLabel: "normal", PickerNote: largeNote,
			Reasons: map[string]string{"scope": largeReason},
		}); err != nil {
			t.Fatal(err)
		}
		if project == "uadd3" {
			secondUadd3 = newestUadd3
			newestUadd3 = sid
		}
	}
	// First check the unpaged query.agents call to record the size of the old path.
	if raw, err := w.d.call(context.Background(), "query.agents", protocol.QueryAgents{}); err != nil {
		t.Logf("old query.agents failed as expected: %v", err)
	} else {
		t.Logf("old query.agents size: %d bytes", len(raw))
	}

	out, err := w.d.runCTOToolRaw(context.Background(), "agent_workers_find", json.RawMessage(`{"project":"uadd3","started_by":"anyone","state":"any","detail":"full","limit":1}`))
	if err != nil {
		t.Fatalf("agent_workers_find detail=full failed: %v", err)
	}
	b, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("detail=full limit=1 answer: %d bytes", len(b))
	if len(b) >= 64*1024 {
		t.Fatalf("worker full answer = %d bytes, want < 64 KB", len(b))
	}
	var result struct {
		Items []struct {
			ID         string `json:"id"`
			PickerNote string `json:"picker_note"`
			Caller     struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"caller"`
		} `json:"items"`
		Total      int    `json:"total"`
		NextCursor string `json:"next_cursor"`
	}
	if err := json.Unmarshal(b, &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Items) != 1 || result.Items[0].ID != newestUadd3 {
		t.Fatalf("items = %+v, want newest uadd3 worker %s", result.Items, newestUadd3)
	}
	if result.Total != 12 {
		t.Fatalf("total = %d, want 12", result.Total)
	}
	if result.NextCursor == "" {
		t.Fatal("next_cursor is empty, want cursor for next page")
	}
	if result.Items[0].Caller.ID != caller || result.Items[0].Caller.Name != "lead" {
		t.Fatalf("caller = %+v, want %s (lead)", result.Items[0].Caller, caller)
	}
	if !strings.Contains(result.Items[0].PickerNote, "truncated") || !strings.Contains(result.Items[0].PickerNote, fmt.Sprintf("%d", len(largeNote))) {
		t.Fatalf("picker_note = %q, want truncated preview with length %d", result.Items[0].PickerNote, len(largeNote))
	}
	// Follow cursor to verify paging works seamlessly across the gateway.
	page2Args, _ := json.Marshal(map[string]any{
		"project": "uadd3", "started_by": "anyone", "state": "any",
		"detail": "full", "limit": 1, "cursor": result.NextCursor,
	})
	out2, err := w.d.runCTOToolRaw(context.Background(), "agent_workers_find", page2Args)
	if err != nil {
		t.Fatalf("page 2 failed: %v", err)
	}
	b2, err := json.Marshal(out2)
	if err != nil {
		t.Fatal(err)
	}
	var result2 struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
		Total int `json:"total"`
	}
	if err := json.Unmarshal(b2, &result2); err != nil {
		t.Fatal(err)
	}
	if len(result2.Items) != 1 || result2.Items[0].ID != secondUadd3 || result2.Total != 12 {
		t.Fatalf("page 2 = %+v, want %s with total 12", result2, secondUadd3)
	}
}

func TestWorkersFindFullSingleHugeAssessment(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	st := g.gw.Store()
	huge := strings.Repeat("x", 2*1024*1024)
	worker, err := st.UpsertSession(w.d.NodeID(), protocol.SessionInfo{
		Harness: "codex", NativeID: "huge-worker",
		Worker: &protocol.WorkerInfo{
			ID: "w_huge", Owner: w.ownerID(), Project: "uadd3",
			StartedAt: 100, Task: huge, Title: huge,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RecordWorkerAssessment(protocol.WorkerAssessment{
		RunID: "r_huge", SessionID: worker, StartedAt: 100, AssessedAt: 100,
		Label: "normal", PickerLabel: "normal", PickerNote: huge, Error: huge,
		Reasons: map[string]string{"scope": huge, "reasoning": huge},
	}); err != nil {
		t.Fatal(err)
	}
	out, err := w.d.runCTOToolRaw(context.Background(), "agent_workers_find", json.RawMessage(`{"project":"uadd3","started_by":"anyone","state":"any","detail":"full","limit":1}`))
	if err != nil {
		t.Fatalf("agent_workers_find detail=full failed: %v", err)
	}
	b, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("single huge worker detail=full answer: %d bytes", len(b))
	if len(b) >= 64*1024 {
		t.Fatalf("worker full answer = %d bytes, want < 64 KB", len(b))
	}
}

func TestWorkersFindConciseProjectFilter(t *testing.T) {
	g := startGateway(t, t.TempDir(), "")
	w := startWorkerNode(t, g, shortSet, nil)
	st := g.gw.Store()
	alpha, err := st.UpsertSession(w.d.NodeID(), protocol.SessionInfo{
		Harness: "codex", NativeID: "alpha-w",
		Worker: &protocol.WorkerInfo{ID: "w_alpha", Owner: w.ownerID(), Project: "alpha", StartedAt: 10, Task: "alpha task"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertSession(w.d.NodeID(), protocol.SessionInfo{
		Harness: "codex", NativeID: "beta-w",
		Worker: &protocol.WorkerInfo{ID: "w_beta", Owner: w.ownerID(), Project: "beta", StartedAt: 20, Task: "beta task"},
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := w.d.call(context.Background(), "query.agents", protocol.QueryAgents{WorkerRead: true, WorkerProject: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	var res protocol.AgentsResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	var workerIDs []string
	for _, a := range res.Agents {
		if a.Worker != nil {
			workerIDs = append(workerIDs, a.SessionID)
		}
	}
	if len(workerIDs) != 1 || workerIDs[0] != alpha {
		t.Fatalf("query.agents worker IDs = %v, want [%s]", workerIDs, alpha)
	}
	out, err := w.d.runCTOToolRaw(context.Background(), "agent_workers_find", json.RawMessage(`{"project":"alpha","started_by":"anyone","state":"any"}`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(out)
	var page struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
		Total int `json:"total"`
	}
	if err := json.Unmarshal(b, &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].ID != alpha || page.Total != 1 {
		t.Fatalf("agent_workers_find = %s, want only %s with total 1", b, alpha)
	}
}
