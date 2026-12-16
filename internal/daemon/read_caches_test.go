package daemon

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

const cacheTestClaude = "11111111-2222-3333-4444-555555555555"

func cacheTestDaemon(t *testing.T, agents []protocol.AgentView) (*Daemon, *int) {
	t.Helper()
	calls := 0
	d := &Daemon{
		cfg: Config{NodeID: "n1", testGatewayCall: func(_ context.Context, typ string, params any) (json.RawMessage, bool, error) {
			if typ == "query.agent" {
				out, err := json.Marshal(map[string]any{"agent": protocol.AgentView{SessionID: "s_owner", Harness: "claude",
					Profile: protocol.Profile{Name: "The owner"}}})
				return out, true, err
			}
			if typ != "query.agents" {
				return nil, false, nil
			}
			if q, ok := params.(protocol.QueryAgents); ok && q.WorkersOwnedBy == "s_owner" && q.IncludeOwners {
				t.Errorf("the workers panel asked for the owner row")
			}
			calls++
			out, err := json.Marshal(protocol.AgentsResult{Agents: agents})
			return out, true, err
		}},
		sessions: map[string]*localSession{key("claude", cacheTestClaude): {
			info: protocol.SessionInfo{Harness: "claude", NativeID: cacheTestClaude, Name: "The owner"}, sessionID: "s_owner"}},
	}
	return d, &calls
}

// The Claude worker panel polls every three seconds. One answer serves every
// poll until the workers topic moves, so the gateway sees one read, not one
// per poll.
func TestWorkersPanelPollIsReadOnceUntilTheWorkersTopicMoves(t *testing.T) {
	d, calls := cacheTestDaemon(t, nil)
	q := protocol.WorkersQuery{OwnerClaude: cacheTestClaude, Recent: true}
	for i := 0; i < 60; i++ {
		if _, err := d.workersView(context.Background(), q); err != nil {
			t.Fatal(err)
		}
	}
	if *calls != 1 {
		t.Fatalf("60 polls read the gateway %d times, want 1", *calls)
	}
	// A topic push is the signal to read again.
	l := &link{}
	d.topics.link = l
	d.topics.publish(l, protocol.TopicEvent{Topic: protocol.TopicWorkers, Version: 2})
	if _, err := d.workersView(context.Background(), q); err != nil {
		t.Fatal(err)
	}
	if *calls != 2 {
		t.Fatalf("the workers topic moved and the panel read %d times, want 2", *calls)
	}
	// The same version is not read again.
	for i := 0; i < 10; i++ {
		if _, err := d.workersView(context.Background(), q); err != nil {
			t.Fatal(err)
		}
	}
	if *calls != 2 {
		t.Fatalf("an unmoved topic cost %d reads, want 2", *calls)
	}
	t.Logf("workers panel: 70 polls, %d gateway reads", *calls)
}

// A panel with no worker gets an empty answer, not a full row for its owner.
func TestWorkersPanelOfOneOwnerAsksForNoOwnerRow(t *testing.T) {
	agent := protocol.AgentView{SessionID: "s_owner", NodeID: "n1", Harness: "claude", Profile: protocol.Profile{Name: "The owner"}}
	d, _ := cacheTestDaemon(t, []protocol.AgentView{agent})
	res, err := d.workersView(context.Background(), protocol.WorkersQuery{OwnerClaude: cacheTestClaude, Recent: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Workers) != 0 {
		t.Fatalf("a panel with no workers shows %+v", res.Workers)
	}
	out, _ := json.Marshal(res)
	if string(out) != `{"workers":[]}` {
		t.Fatalf("the empty panel answer is %s", out)
	}
}

// A worker row without the owner row still names the owner, from the gateway
// record the panel asked about.
func TestWorkersPanelNamesTheOwnerWithoutTheOwnerRow(t *testing.T) {
	worker := protocol.AgentView{SessionID: "s_worker", NodeID: "n1", Harness: "opencode", Online: true, Status: "busy",
		Worker: &protocol.WorkerInfo{ID: "s_worker", Owner: "s_owner", Project: "shop", StartedAt: 1}}
	d, _ := cacheTestDaemon(t, []protocol.AgentView{worker})
	res, err := d.workersView(context.Background(), protocol.WorkersQuery{OwnerClaude: cacheTestClaude, Recent: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Workers) != 1 || res.Workers[0].OwnerName != "The owner" {
		t.Fatalf("the owner name: %+v", res.Workers)
	}
}

// A rename lives in the gateway. The local session keeps the harness title it
// was discovered with, so that title must not name the owner when the agent
// list leaves the owner row out.
func TestWorkersPanelNamesTheOwnerByItsCurrentName(t *testing.T) {
	worker := protocol.AgentView{SessionID: "s_worker", NodeID: "n1", Harness: "opencode", Online: true, Status: "busy",
		Worker: &protocol.WorkerInfo{ID: "s_worker", Owner: "s_owner", Project: "shop", StartedAt: 1}}
	d := &Daemon{
		cfg: Config{NodeID: "n1", testGatewayCall: func(_ context.Context, typ string, params any) (json.RawMessage, bool, error) {
			switch typ {
			case "query.agents":
				out, err := json.Marshal(protocol.AgentsResult{Agents: []protocol.AgentView{worker}})
				return out, true, err
			case "query.agent":
				if q, _ := params.(protocol.QueryAgent); q.SessionID != "s_owner" {
					t.Errorf("query.agent asked for %q, want s_owner", q.SessionID)
				}
				out, err := json.Marshal(map[string]any{"agent": protocol.AgentView{SessionID: "s_owner", Harness: "claude",
					Profile: protocol.Profile{Name: "agent-net lead"}}})
				return out, true, err
			}
			return nil, false, nil
		}},
		sessions: map[string]*localSession{key("claude", cacheTestClaude): {
			info: protocol.SessionInfo{Harness: "claude", NativeID: cacheTestClaude, Name: "agent-net-v0.5.32-readiness"}, sessionID: "s_owner"}},
	}
	res, err := d.workersView(context.Background(), protocol.WorkersQuery{OwnerClaude: cacheTestClaude, Recent: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Workers) != 1 || res.Workers[0].OwnerName != "agent-net lead" {
		t.Fatalf("the owner name: %+v", res.Workers)
	}
	t.Logf("worker.owner_name = %q, the current agent-net name", res.Workers[0].OwnerName)
}

// The node check behind session_text ran on every poll, once a second. The
// text path keeps its answer; the enter path still reads it live.
func TestCTOTextPollAsksForTheHostingNodeOnce(t *testing.T) {
	calls := 0
	d := &Daemon{cfg: Config{NodeID: "n1", testGatewayCall: func(_ context.Context, typ string, _ any) (json.RawMessage, bool, error) {
		if typ != "query.agents" {
			return nil, false, nil
		}
		calls++
		out, err := json.Marshal(protocol.AgentsResult{Agents: []protocol.AgentView{
			{SessionID: "s_cto", NodeID: "n1", Harness: "cto"}}})
		return out, true, err
	}}}
	for i := 0; i < 60; i++ {
		if !d.ctoOnThisNodeCached(context.Background()) {
			t.Fatal("the CTO is on this node")
		}
	}
	if calls != 1 {
		t.Fatalf("60 text polls read the gateway %d times, want 1", calls)
	}
	if !d.ctoOnThisNode(context.Background()) || calls != 2 {
		t.Fatalf("the enter path reused the cache: %d reads", calls)
	}
	t.Logf("CTO host check: 60 text polls, 1 gateway read")
}

// The settings migration rewrites one row. It runs once per daemon, not on
// every read of the settings.
func TestCTOSettingsMigrationRunsOnce(t *testing.T) {
	d, st, _ := newStateCleanupDaemon(t)
	if err := d.migrateCTOModelSettings(protocol.CTOSettings{}); err != nil {
		t.Fatal(err)
	}
	var migrated int
	if err := st.db.QueryRow(`SELECT models_migrated FROM cto WHERE id=1`).Scan(&migrated); err != nil {
		t.Fatal(err)
	}
	if migrated != 1 {
		t.Fatalf("the first migration left models_migrated=%d", migrated)
	}
	// A second run would write the flag again. The marker is cleared here and
	// must stay cleared.
	if _, err := st.db.Exec(`UPDATE cto SET models_migrated=0 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if err := d.migrateCTOModelSettings(protocol.CTOSettings{}); err != nil {
		t.Fatal(err)
	}
	if err := st.db.QueryRow(`SELECT models_migrated FROM cto WHERE id=1`).Scan(&migrated); err != nil {
		t.Fatal(err)
	}
	if migrated != 0 {
		t.Fatal("the settings migration ran again")
	}
}

// A live harness model read costs a harness process. The settings reader asks
// for it directly, so the answer is kept for its short life.
func TestHarnessModelsReadIsKept(t *testing.T) {
	calls := 0
	d := &Daemon{cfg: Config{ListModels: func(context.Context, string) ([]string, error) {
		calls++
		return []string{"provider/model"}, nil
	}}}
	for i := 0; i < 5; i++ {
		models, err := d.readHarnessModels(context.Background(), "opencode")
		if err != nil || len(models) != 1 {
			t.Fatalf("models %v: %v", models, err)
		}
	}
	if calls != 1 {
		t.Fatalf("5 settings reads started the harness %d times, want 1", calls)
	}
}

// A cache entry older than its fallback life is read again even when no topic
// version is known.
func TestWorkersPanelCacheHasAFallbackLife(t *testing.T) {
	d, calls := cacheTestDaemon(t, nil)
	q := protocol.WorkersQuery{OwnerClaude: cacheTestClaude, Recent: true}
	if _, err := d.workersView(context.Background(), q); err != nil {
		t.Fatal(err)
	}
	key := cacheTestClaude + "\x00true"
	e, ok := d.workersReads.get(key)
	if !ok {
		t.Fatal("the answer was not kept")
	}
	e.at = time.Now().Add(-workersViewCacheFor - time.Second)
	d.workersReads.put(key, e)
	if _, err := d.workersView(context.Background(), q); err != nil {
		t.Fatal(err)
	}
	if *calls != 2 {
		t.Fatalf("an old answer was served: %d reads", *calls)
	}
}

// A Claude session that polled once and stopped must not leave a row in the
// cache for the life of the daemon.
func TestWorkersPanelCacheDropsOldEntries(t *testing.T) {
	c := &workersViewCache{}
	now := time.Now()
	c.put("gone", workersViewEntry{at: now.Add(-workersViewTopicCacheFor - time.Second)})
	c.put("live", workersViewEntry{at: now})
	if _, ok := c.get("gone"); ok {
		t.Fatal("an entry past the topic lifetime stayed in the cache")
	}
	if _, ok := c.get("live"); !ok {
		t.Fatal("the new entry was dropped")
	}
}
