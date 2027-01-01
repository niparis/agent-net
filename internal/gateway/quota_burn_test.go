package gateway

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/sqlitecache"
)

// burnGateway is a gateway with a fixed clock and one machine.
func burnGateway(t *testing.T) (*Gateway, string, *clock) {
	t.Helper()
	g, node := mcpGateway(t)
	c := &clock{t: time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC)}
	g.store.now = c.now
	return g, node, c
}

// finishedWorker records an ended worker session with its tokens and one run.
func finishedWorker(t *testing.T, g *Gateway, node, harness, model string, tokens int64, start, end time.Time) string {
	t.Helper()
	id, err := g.store.UpsertSession(node, protocol.SessionInfo{Harness: harness, NativeID: "n" + start.String() + model, Model: model,
		Worker: &protocol.WorkerInfo{ID: "w", Tokens: tokens, StartedAt: start.Unix()}})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.store.RecordWorkerRun(protocol.WorkerRun{NodeID: node, SessionID: id, Harness: harness, Model: model,
		Outcome: protocol.OutcomeComplete, StartedAt: start.Unix(), EndedAt: end.Unix()}); err != nil {
		t.Fatal(err)
	}
	if err := g.store.SetWorkerSessionEnded(node, id); err != nil {
		t.Fatal(err)
	}
	return id
}

// A quota failure teaches the size of the window: the tokens that the provider's
// workers used in the window before it.
func TestAgyQuotaFailureLearnsTheBudget(t *testing.T) {
	t.Parallel()
	g, node, c := burnGateway(t)
	// Two agy workers used 1.5M and 2.5M tokens in the last day. A third one
	// ran a month ago and is outside any window.
	finishedWorker(t, g, node, "agy", "gemini-4-argon-high", 1_500_000, c.t.Add(-3*time.Hour), c.t.Add(-2*time.Hour))
	finishedWorker(t, g, node, "agy", "gemini-4-argon-high", 2_500_000, c.t.Add(-2*time.Hour), c.t.Add(-time.Hour))
	finishedWorker(t, g, node, "agy", "gemini-4-argon-high", 9_000_000, c.t.Add(-40*24*time.Hour), c.t.Add(-40*24*time.Hour+time.Hour))
	// A worker of another provider does not count.
	finishedWorker(t, g, node, "codex", "gpt-6.1-sol", 7_000_000, c.t.Add(-2*time.Hour), c.t.Add(-time.Hour))

	failing, err := g.store.UpsertSession(node, protocol.SessionInfo{Harness: "agy", NativeID: "failing", Model: "gemini-4-argon-high",
		Worker: &protocol.WorkerInfo{ID: "w_fail", Tokens: 1_000_000, StartedAt: c.t.Add(-30 * time.Minute).Unix()}})
	if err != nil {
		t.Fatal(err)
	}
	nc := &nodeConn{id: node}
	raw, _ := json.Marshal(protocol.WorkerStopped{SessionID: failing, WorkerID: "w_fail", Project: "alpha", Harness: "agy", Model: "gemini-4-argon-high",
		StartedAt: c.t.Add(-30 * time.Minute).Unix(), Reason: protocol.StopRunFailed,
		Failure: "Antigravity result ERROR error: Individual quota reached. Resets in 134h28m52s."})
	if _, err := g.handleWorker(context.Background(), nc, "worker.stopped", raw); err != nil {
		t.Fatal(err)
	}
	budgets, err := g.store.quotaBudgets("agy")
	if err != nil || len(budgets) != 1 {
		t.Fatalf("budgets %v, %v", budgets, err)
	}
	// The reset is 134 hours away: a weekly window. The failing run's own
	// 1M tokens count, the run from 40 days ago and the codex run do not.
	if want := int64(5_000_000); budgets[0].WindowSeconds != int64(7*24*time.Hour/time.Second) || budgets[0].Tokens != want {
		t.Fatalf("learned %+v, want a weekly window of %d tokens", budgets[0], want)
	}
	if other, _ := g.store.quotaBudgets("codex"); len(other) != 0 {
		t.Fatalf("another provider learned %v", other)
	}
}

// Running workers on every machine make the burn of a provider, with the
// budget it learned, and the picker holds the next start when it would not last.
func TestWithQuotaBurnHoldsTheNextStartOnAProviderThatWouldRunOut(t *testing.T) {
	t.Parallel()
	g, node, c := burnGateway(t)
	if _, err := g.store.db.Exec(`INSERT INTO quota_blocks (node_id, provider, window_id, resets_at, at, window_seconds, budget_tokens) VALUES ('', 'codex', 'w' || ?1, 0, 1, ?1, 4000000)`, int64(5*time.Hour/time.Second)); err != nil {
		t.Fatal(err)
	}
	// Finished workers set how long a run lasts: 30 minutes.
	finishedWorker(t, g, node, "codex", "gpt-6.1-sol", 100, c.t.Add(-9*time.Hour), c.t.Add(-9*time.Hour+30*time.Minute))
	for i := 0; i < 5; i++ {
		id, err := g.store.UpsertSession(node, protocol.SessionInfo{Harness: "codex", NativeID: "run" + string(rune('a'+i)), Model: "gpt-6.1-sol", Status: "busy",
			Worker: &protocol.WorkerInfo{ID: "w" + string(rune('a'+i)), Tokens: 600_000, StartedAt: c.t.Add(-20 * time.Minute).Unix()}})
		if err != nil {
			t.Fatal(err)
		}
		_ = id
	}
	agents, err := g.store.Agents(protocol.QueryAgents{OnlineOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	q := g.withQuotaBurn(nil, agents)
	reason, hold := protocol.QuotaBurnHold(q, "codex", "gpt-6.1-sol")
	if !hold || !strings.Contains(reason, "learned") || !strings.Contains(reason, "5 running") {
		t.Fatalf("hold=%v reason=%q", hold, reason)
	}
	// Another provider has no running worker: nothing to hold.
	if reason, hold := protocol.QuotaBurnHold(q, "agy", ""); hold {
		t.Fatalf("agy held: %s", reason)
	}
	// A provider with plenty of quota is unaffected: a larger budget lets the start go.
	if _, err := g.store.db.Exec(`UPDATE quota_blocks SET budget_tokens = 400000000 WHERE node_id = ''`); err != nil {
		t.Fatal(err)
	}
	q = g.withQuotaBurn(nil, agents)
	if reason, hold := protocol.QuotaBurnHold(q, "codex", "gpt-6.1-sol"); hold {
		t.Fatalf("plenty of quota held: %s", reason)
	}
	// With no worker running, the store is not read and the reading is returned as it is.
	if got := g.withQuotaBurn(nil, nil); got != nil {
		t.Fatalf("no running worker changed the reading: %+v", got)
	}
}

// Five Codex workers burn the learned budget of the 5 hour window. The next
// automatic start goes to another provider and says why. A start that can run
// only on Codex is refused with the hold, and a Codex start with plenty of
// budget left is not touched.
func TestAutomaticStartLeavesAProviderThatWouldRunOut(t *testing.T) {
	t.Parallel()
	g, node, owner, _, c := setupFloorGateway(t)
	nc := g.conns[node]
	if _, err := g.store.db.Exec(`INSERT INTO quota_blocks (node_id, provider, window_id, resets_at, at, window_seconds, budget_tokens) VALUES ('', 'codex', 'w' || ?1, 0, 1, ?1, 4000000)`, int64(5*time.Hour/time.Second)); err != nil {
		t.Fatal(err)
	}
	finishedWorker(t, g, node, "codex", "gpt-6.1-terra", 100, c.t.Add(-9*time.Hour), c.t.Add(-9*time.Hour+30*time.Minute))
	for i := 0; i < 5; i++ {
		if _, err := g.store.UpsertSession(node, protocol.SessionInfo{Harness: "codex", NativeID: "run" + string(rune('a'+i)), Model: "gpt-6.1-terra", Status: "busy",
			Worker: &protocol.WorkerInfo{ID: "w" + string(rune('a'+i)), Tokens: 600_000, StartedAt: c.t.Add(-20 * time.Minute).Unix()}}); err != nil {
			t.Fatal(err)
		}
	}
	start := func(harness string) (protocol.WorkerStartAnswer, error) {
		return g.workerStart(context.Background(), nc, protocol.WorkerStartFrame{Owner: owner, Level: "hard",
			WorkerStartRequest: protocol.WorkerStartRequest{Project: "alpha", Task: "test", Harness: harness, Model: "auto"}}, true)
	}
	for i := 0; i < 4; i++ {
		ans, err := start("")
		if err != nil {
			t.Fatalf("start %d: %v", i, err)
		}
		if ans.Harness == "codex" {
			t.Fatalf("start %d went to codex, which would run out: %+v", i, ans)
		}
		if !strings.Contains(ans.ModelNote, "held back for quota: codex") {
			t.Fatalf("start %d note lacks the hold: %q", i, ans.ModelNote)
		}
	}
	_, err := start("codex")
	if err == nil || !strings.Contains(err.Error(), "held back for quota: codex") {
		t.Fatalf("a codex-only start must be refused with the hold: %v", err)
	}
	// The budget is large: Codex is not touched.
	if _, err := g.store.db.Exec(`UPDATE quota_blocks SET budget_tokens = 400000000 WHERE node_id = ''`); err != nil {
		t.Fatal(err)
	}
	ans, err := start("codex")
	if err != nil || ans.Harness != "codex" {
		t.Fatalf("a provider with plenty of quota must start: %+v %v", ans, err)
	}
	if strings.Contains(ans.ModelNote, "held back") {
		t.Fatalf("no hold expected: %q", ans.ModelNote)
	}
}

func addLaunchableNode(t *testing.T, g *Gateway, hostname string, harnesses []protocol.HarnessInfo) string {
	t.Helper()
	id, _, err := g.store.CreateNode(hostname, "linux")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.store.SetNodeHello(id, hostname, "1"); err != nil {
		t.Fatal(err)
	}
	launch := true
	if err := g.store.SetNodeLaunch(id, &launch); err != nil {
		t.Fatal(err)
	}
	if _, err := g.store.SetNodeHarnesses(id, harnesses); err != nil {
		t.Fatal(err)
	}
	if _, err := g.store.db.Exec(`INSERT INTO projects(node_id,path,name,added_at,checked_at) VALUES(?,?,?,0,0)`, id, "/src/alpha", "alpha"); err != nil {
		t.Fatal(err)
	}
	g.mu.Lock()
	g.conns[id] = &nodeConn{id: id}
	g.mu.Unlock()
	t.Cleanup(func() {
		g.mu.Lock()
		delete(g.conns, id)
		g.mu.Unlock()
	})
	return id
}

// One NodesInfo with several online nodes that can launch workers reads the
// finished burn runs and learned budgets once, not once per node.
func TestNodesInfoReadsBurnRunsOnceAcrossNodes(t *testing.T) {
	t.Parallel()
	g, node1, _, _, c := setupFloorGateway(t)
	harnesses := []protocol.HarnessInfo{
		{Name: "claude", Models: []string{"claude-opus-5-5"}},
		{Name: "codex", Models: []string{"gpt-6.1-terra"}},
	}
	addLaunchableNode(t, g, "box2", harnesses)
	addLaunchableNode(t, g, "box3", harnesses)
	if _, err := g.store.db.Exec(`INSERT INTO quota_blocks (node_id, provider, window_id, resets_at, at, window_seconds, budget_tokens) VALUES ('', 'codex', 'w18000', 0, 1, 18000, 4000000)`); err != nil {
		t.Fatal(err)
	}
	finishedWorker(t, g, node1, "codex", "gpt-6.1-terra", 500_000, c.t.Add(-3*time.Hour), c.t.Add(-2*time.Hour))
	if _, err := g.store.UpsertSession(node1, protocol.SessionInfo{Harness: "codex", NativeID: "running1", Model: "gpt-6.1-terra", Status: "busy",
		Worker: &protocol.WorkerInfo{ID: "w_run", Tokens: 200_000, StartedAt: c.t.Add(-15 * time.Minute).Unix()}}); err != nil {
		t.Fatal(err)
	}
	var burnReads, budgetReads atomic.Int64
	g.store.connector.SetObserver(func(st sqlitecache.Statement) {
		if strings.Contains(st.Query, "FROM worker_runs r LEFT JOIN sessions s") {
			burnReads.Add(1)
		}
		if strings.Contains(st.Query, "FROM quota_blocks") && strings.Contains(st.Query, "budget_tokens > 0") {
			budgetReads.Add(1)
		}
	})
	defer g.store.connector.SetObserver(nil)
	info, err := g.NodesInfo()
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Nodes) != 3 {
		t.Fatalf("got %d nodes, want 3", len(info.Nodes))
	}
	t.Logf("NodesInfo (3 online launchable nodes): BurnRuns=%d QuotaBudgets=%d", burnReads.Load(), budgetReads.Load())
	if got := burnReads.Load(); got != 1 {
		t.Fatalf("NodesInfo read BurnRuns %d times for 3 online launchable nodes, want 1", got)
	}
	if got := budgetReads.Load(); got != 1 {
		t.Fatalf("NodesInfo read QuotaBudgets %d times for 3 online launchable nodes and 1 provider, want 1", got)
	}
}

// A queue pass with 3 queued starts and 3 full online launchable nodes must
// not call NodesInfo (or read BurnRuns) repeatedly per queued start.
func TestDrainQueueBurnRunsCount(t *testing.T) {
	g, node1, owner, _, c := setupFloorGateway(t)
	t.Cleanup(g.stopBackground)
	t.Cleanup(func() {
		g.mu.Lock()
		if nc := g.conns[node1]; nc != nil && nc.ws == nil {
			delete(g.conns, node1)
		}
		g.mu.Unlock()
	})
	harnesses := []protocol.HarnessInfo{
		{Name: "claude", Models: []string{"claude-opus-5-5"}},
		{Name: "codex", Models: []string{"gpt-6.1-terra"}},
	}
	node2 := addLaunchableNode(t, g, "box2", harnesses)
	node3 := addLaunchableNode(t, g, "box3", harnesses)
	for _, id := range []string{node1, node2, node3} {
		g.usage.set(id, c.now(), protocol.UsageReport{Workers: &protocol.WorkerLoad{Running: 2, Room: protocol.RoomCap, Headroom: 0}})
	}
	if _, err := g.store.db.Exec(`INSERT INTO quota_blocks (node_id, provider, window_id, resets_at, at, window_seconds, budget_tokens) VALUES ('', 'codex', 'w18000', 0, 1, 18000, 4000000)`); err != nil {
		t.Fatal(err)
	}
	finishedWorker(t, g, node1, "codex", "gpt-6.1-terra", 500_000, c.t.Add(-3*time.Hour), c.t.Add(-2*time.Hour))
	if _, err := g.store.UpsertSession(node1, protocol.SessionInfo{Harness: "codex", NativeID: "running1", Model: "gpt-6.1-terra", Status: "busy",
		Worker: &protocol.WorkerInfo{ID: "w_run", Tokens: 200_000, StartedAt: c.t.Add(-15 * time.Minute).Unix()}}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		ans, err := g.workerStart(context.Background(), &nodeConn{id: node1}, protocol.WorkerStartFrame{
			Owner: owner, Level: "normal",
			WorkerStartRequest: protocol.WorkerStartRequest{Project: "alpha", Task: "queued task", Harness: "codex", Model: "gpt-6.1-terra"},
		})
		if err != nil {
			t.Fatalf("enqueue %d: %v", i, err)
		}
		if !ans.Queued {
			t.Fatalf("start %d was not queued: %+v", i, ans)
		}
	}
	g.bgWG.Wait()
	var burnReads atomic.Int64
	g.store.connector.SetObserver(func(st sqlitecache.Statement) {
		if strings.Contains(st.Query, "FROM worker_runs r LEFT JOIN sessions s") {
			burnReads.Add(1)
		}
	})
	defer g.store.connector.SetObserver(nil)
	g.workers().DrainQueue(context.Background())
	g.bgWG.Wait()
	t.Logf("DrainQueue (3 queued starts, 3 full nodes): BurnRuns=%d", burnReads.Load())
	// Start #1 still runs pickInputs once before shouldQueueWorker re-queues it;
	// starts #2 and #3 stop in WorkerQueueCandidates, and neither Start nor
	// enqueueWaitReason calls NodesInfo anymore.
	if got := burnReads.Load(); got != 1 {
		t.Fatalf("DrainQueue read BurnRuns %d times when all 3 nodes are full, want 1", got)
	}
}
