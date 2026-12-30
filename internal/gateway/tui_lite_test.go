package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// handleBytes runs one gateway request and returns the encoded answer, as it
// goes on the wire to the daemon.
func handleBytes(t *testing.T, g *Gateway, node, typ string, params any) []byte {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	data, err := g.handle(context.Background(), &nodeConn{id: node}, typ, raw)
	if err != nil {
		t.Fatalf("%s: %v", typ, err)
	}
	b, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestTUIAgentsLiteCutsBytes is the byte budget of one TUI refresh. A full
// agent row carries the whole effective charter of its project. The TUI never
// draws that copy; it reads the graph for charters.
func TestTUIAgentsLiteCutsBytes(t *testing.T) {
	f := newBenchFixtureChanges(t, 0) // the agents and nodes queries do not read changes
	long := strings.Repeat("x", protocol.CharterValueMaxBytes)
	for i := 0; i < 20; i++ {
		project := fmt.Sprintf("proj%02d", i)
		if err := f.g.store.SetCharter(project, "purpose", long, "owner"); err != nil {
			t.Fatal(err)
		}
	}
	full := handleBytes(t, f.g, f.nodes[0], "query.agents", protocol.QueryAgents{IncludeOwners: true})
	lite := handleBytes(t, f.g, f.nodes[0], "query.agents", map[string]any{"include_owners": true, "lite": true})
	t.Logf("query.agents full=%d lite=%d", len(full), len(lite))
	if len(lite) >= len(full)*50/100 {
		t.Fatalf("lite agents is %d bytes of %d, want under half", len(lite), len(full))
	}
	var got protocol.AgentsResult
	if err := json.Unmarshal(lite, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Agents) == 0 || got.Agents[0].Charter.Purpose == "" || got.Agents[0].Profile.Name == "" {
		t.Fatalf("lite rows lost what the list draws: %+v", got.Agents)
	}
	if got.Agents[0].Charter.Effective != nil {
		t.Fatal("lite rows still carry the effective charter")
	}
}

// TestTUIVersionMatchesSendNoAgentsOrNodes says a safety refresh whose topic
// did not move costs almost nothing.
func TestTUIVersionMatchesSendNoAgentsOrNodes(t *testing.T) {
	f := newBenchFixtureChanges(t, 0) // the agents and nodes queries do not read changes
	for _, tc := range []struct {
		name   string
		typ    string
		params map[string]any
		ver    uint64
	}{
		{"agents", "query.agents", map[string]any{"include_owners": true}, f.g.topicVersions()[protocol.TopicAgents]},
		{"nodes", "query.nodes", map[string]any{}, f.g.topicVersions()[protocol.TopicNodes]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			full := handleBytes(t, f.g, f.nodes[0], tc.typ, tc.params)
			tc.params["if_version"] = tc.ver
			unchanged := handleBytes(t, f.g, f.nodes[0], tc.typ, tc.params)
			t.Logf("%s full=%d unchanged=%d", tc.typ, len(full), len(unchanged))
			if len(unchanged) >= len(full)/50 {
				t.Fatalf("unchanged %s is %d bytes of %d, want under 2%%", tc.typ, len(unchanged), len(full))
			}
		})
	}
}

// changeBytes makes one open change with a long note on every step, so the
// list payload has the shape a live gateway returns.
func changeBytes(t *testing.T) (*deliveryRig, string) {
	t.Helper()
	r := newDeliveryRig(t)
	res := r.submit(r.a, r.workerSubmit("agent-net/w_1", commitA))
	id := res.Change.Change.ID
	steps := []string{"accept", "review", "test", "merge", "verify", "release", "deploy"}
	note := strings.Repeat("detail ", 700) // about 4.9 KB
	for _, step := range steps {
		if _, err := r.s.db.Exec(`INSERT INTO delivery_evidence(change_id,revision,step,for_step,after_merge,result,commit_hash,fields,by_session,by_model,note,at)
			VALUES(?,1,?,'',0,'pass',?,'{}','s_0','gpt-5.5',?,1)`, id, step, commitA, note); err != nil {
			t.Fatal(err)
		}
	}
	// One failed step keeps its finding on the list screen.
	if _, err := r.s.db.Exec(`INSERT INTO delivery_evidence(change_id,revision,step,for_step,after_merge,result,commit_hash,fields,by_session,by_model,note,at)
		VALUES(?,1,'test','',0,'fail',?,'{}','s_0','gpt-5.5','the suite fails on main too',2)`, id, commitA); err != nil {
		t.Fatal(err)
	}
	return r, id
}

func TestTUIChangeListLiteCutsBytes(t *testing.T) {
	r, id := changeBytes(t)
	full := handleBytes(t, r.g, r.a, protocol.FrameChangeList, map[string]any{"state": protocol.ChangeListActive})
	lite := handleBytes(t, r.g, r.a, protocol.FrameChangeList, map[string]any{"state": protocol.ChangeListActive, "lite": true})
	t.Logf("change.list full=%d lite=%d", len(full), len(lite))
	if len(lite) >= len(full)*60/100 {
		t.Fatalf("lite change list is %d bytes of %d, want under 60%%", len(lite), len(full))
	}
	var got protocol.ChangeListResult
	if err := json.Unmarshal(lite, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Changes) != 1 || got.Changes[0].Change.ID != id || got.Changes[0].Change.Title == "" {
		t.Fatalf("lite rows lost the list fields: %+v", got.Changes)
	}
	finding := ""
	for _, st := range got.Changes[0].Steps {
		if st.Step == "test" && st.Evidence != nil {
			finding = st.Evidence.Note
		}
	}
	if finding != "the suite fails on main too" {
		t.Fatalf("lite list lost the failed step finding: %q", finding)
	}
	version := r.s.readStamp(topicTables[protocol.TopicChanges])
	unchanged := handleBytes(t, r.g, r.a, protocol.FrameChangeList, map[string]any{"state": protocol.ChangeListActive, "if_version": version})
	t.Logf("change.list unchanged=%d", len(unchanged))
	if len(unchanged) >= len(full)/50 {
		t.Fatalf("unchanged change list is %d bytes of %d, want under 2%%", len(unchanged), len(full))
	}
	// The full read still carries the detail note, which is what opening the
	// change asks for through change.get.
	detail := handleBytes(t, r.g, r.a, protocol.FrameChangeGet, protocol.ChangeGetRequest{ChangeID: id})
	if !strings.Contains(string(detail), strings.Repeat("detail ", 10)) {
		t.Fatal("change.get no longer returns the full evidence")
	}
}

// TestTUIAgentsLiteDropsEndedWorkers seeds 2000 realistic ended workers, 30
// offline non-worker sessions, and 30 online non-worker sessions (plus one
// live worker and one online worker whose status is already ended). The TUI's
// Lite list must fit well under 256 KB with every non-worker session and live
// worker present, while full and WorkerRead queries still see ended workers.
func TestTUIAgentsLiteDropsEndedWorkers(t *testing.T) {
	r := newDeliveryRig(t)
	now := r.s.now().Unix()
	nowNs := r.s.now().UnixNano()
	const (
		endedWorkers   = 2000
		offlineAgents  = 30
		onlineAgents   = 30
		liteBudgetByte = 256 * 1024
	)

	tx, err := r.s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	insertSession := func(id, node, harness, name, status string, online int, workerJSON, workerTitle string, started int64) {
		t.Helper()
		cwd := "/work/agent-net/worktrees/" + id
		_, err := tx.Exec(`INSERT INTO sessions (
			id, node_id, harness, native_id, name, cwd, status, online,
			last_seen, last_active, repo_root, repo_project, repo_worktree,
			repo_branch, model, worker, worker_title, worker_started, created_at
		) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			id, node, harness, "native-"+id, name, cwd, status, online,
			nowNs, nowNs, "/work/agent-net", "agent-net", cwd,
			"agent-net/"+id, "claude-sonnet-4-6", workerJSON, workerTitle, started, nowNs)
		if err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}

	// Realistic ~2.3 KB Lite worker row: long task brief, title, owner, project,
	// assessment scores, repo metadata, and branch/worktree paths.
	task := strings.Repeat("Investigate and fix the Lite query.agents payload size regression. ", 22)
	assessment := &protocol.WorkerAssessment{
		Reasoning: 3, Scope: 2, Coupling: 2, Uncertainty: 2, Verification: 2, Risk: 2,
		D: 2.3, Label: "normal", PickerLabel: "normal",
		Reasons:      map[string]string{"scope": strings.Repeat("reason ", 20)},
		PickerNote:   strings.Repeat("picker note ", 10),
		JudgeHarness: "claude", JudgeModel: "claude-opus-4-6", RulesVersion: "v1",
	}
	workerBytes, err := json.Marshal(protocol.WorkerInfo{
		ID: "w_hist", Owner: r.caller, Project: "agent-net",
		StartedAt: now - 3600, Task: task, Title: "Fix Lite agent list payload size",
		DifficultyAsked: "normal", DifficultyUsed: "normal", Assessment: assessment,
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < endedWorkers; i++ {
		id := fmt.Sprintf("s_endw_%04d", i)
		online, status := 0, "ended"
		if i == 0 {
			online, status = 1, "ended"
		} else if i == 1 {
			online, status = 1, "exited"
		}
		insertSession(id, r.a, "claude", fmt.Sprintf("agent-net worker %d", i), status, online, string(workerBytes), "Fix Lite agent list payload size", now-3600)
	}
	liveWorkerID := "s_livew_0000"
	liveWorkerBytes, err := json.Marshal(protocol.WorkerInfo{
		ID: "w_live", Owner: r.caller, Project: "agent-net",
		StartedAt: now - 60, Task: "Live worker task", Title: "Live worker",
		DifficultyAsked: "normal", DifficultyUsed: "normal",
	})
	if err != nil {
		t.Fatal(err)
	}
	insertSession(liveWorkerID, r.a, "claude", "agent-net worker live", "busy", 1, string(liveWorkerBytes), "Live worker", now-60)

	wantIDs := map[string]bool{liveWorkerID: true}
	for i := 0; i < offlineAgents; i++ {
		id := fmt.Sprintf("s_off_%02d", i)
		insertSession(id, r.a, "claude", fmt.Sprintf("offline-%02d", i), "offline", 0, "", "", 0)
		wantIDs[id] = true
	}
	for i := 0; i < onlineAgents; i++ {
		id := fmt.Sprintf("s_on_%02d", i)
		insertSession(id, r.a, "claude", fmt.Sprintf("online-%02d", i), "idle", 1, "", "", 0)
		wantIDs[id] = true
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	raw, err := json.Marshal(protocol.QueryAgents{IncludeOwners: true, Lite: true, WantETag: true})
	if err != nil {
		t.Fatal(err)
	}
	data, err := r.g.handle(context.Background(), &nodeConn{id: r.a}, "query.agents", raw)
	if err != nil {
		t.Fatalf("query.agents lite: %v", err)
	}
	reply, err := answerFrame("1", data, nil)
	if err != nil {
		t.Fatalf("answerFrame: %v", err)
	}
	var env struct {
		OK    bool            `json:"ok"`
		Error string          `json:"error"`
		Data  json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(reply, &env); err != nil {
		t.Fatalf("unmarshal frame: %v", err)
	}
	if env.Error != "" {
		rawReply, _ := protocol.EncodeResult("1", data, nil)
		t.Fatalf("lite query.agents frame error (unclipped=%d bytes): %s", len(rawReply), env.Error)
	}
	t.Logf("query.agents lite frame=%d bytes", len(reply))
	if len(reply) >= liteBudgetByte {
		t.Fatalf("lite query.agents frame is %d bytes, want under %d", len(reply), liteBudgetByte)
	}
	var got protocol.AgentsResult
	if err := json.Unmarshal(env.Data, &got); err != nil {
		t.Fatalf("unmarshal agents result: %v", err)
	}
	seen := make(map[string]bool, len(got.Agents))
	for _, a := range got.Agents {
		seen[a.SessionID] = true
		if strings.HasPrefix(a.SessionID, "s_endw_") {
			t.Fatalf("ended worker %s leaked into lite result (online=%v status=%q)", a.SessionID, a.Online, a.Status)
		}
	}
	for id := range wantIDs {
		if !seen[id] {
			t.Errorf("missing expected session %s in lite result", id)
		}
	}
	// WorkerRead must still see ended workers.
	wraw, err := json.Marshal(protocol.QueryAgents{WorkerRead: true, WorkerState: "ended", WorkerLimit: 5})
	if err != nil {
		t.Fatal(err)
	}
	wdata, err := r.g.handle(context.Background(), &nodeConn{id: r.a}, "query.agents", wraw)
	if err != nil {
		t.Fatalf("query.agents worker_read: %v", err)
	}
	wb, err := json.Marshal(wdata)
	if err != nil {
		t.Fatal(err)
	}
	var wgot protocol.AgentsResult
	if err := json.Unmarshal(wb, &wgot); err != nil {
		t.Fatal(err)
	}
	if wgot.WorkerTotal == 0 {
		t.Fatal("worker_read ended workers returned 0, want ended workers preserved")
	}
}
