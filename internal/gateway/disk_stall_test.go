package gateway

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/sessions"
	"github.com/niparis/agent-net/internal/sqlitecache"
)

// TestGatewayAnswersDuringDiskStall simulates a stalled SQLite layer where
// every read that misses memory and every write stalls for 10 s (released on
// cleanup so the test finishes fast). Warm everyday queries and heartbeats must
// still answer in under 200 ms, and heartbeats must flush once disk recovers.
func TestGatewayAnswersDuringDiskStall(t *testing.T) {
	g, err := New(Options{DataDir: seededDataDir(t), Retention: DefaultRetention()})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	c := &clock{t: time.Date(2026, 12, 27, 1, 0, 0, 0, time.UTC)}
	g.store.now = c.now

	node, _, err := g.store.CreateNode("box", "linux")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.store.SetNodeHello(node, "box", "v0.0.0-test"); err != nil {
		t.Fatal(err)
	}
	nc := &nodeConn{id: node}
	ctx := context.Background()

	si := protocol.SessionInfo{
		Harness:    "claude",
		NativeID:   "stall-1",
		Name:       "alpha",
		Cwd:        "/code/alpha",
		Status:     "idle",
		LastActive: c.t.Unix(),
		Repo:       protocol.RepoInfo{Root: "/code/alpha", Project: "alpha"},
	}
	upsertRaw, _ := json.Marshal(protocol.SessionUpsert{Session: si})
	if _, err := g.handle(ctx, nc, "session.upsert", upsertRaw); err != nil {
		t.Fatal(err)
	}

	// Warm everyday reads and background checks.
	agentsRaw, _ := json.Marshal(protocol.QueryAgents{})
	if _, err := g.handle(ctx, nc, "query.agents", agentsRaw); err != nil {
		t.Fatal(err)
	}
	projectsRaw, _ := json.Marshal(protocol.QueryProjects{})
	if _, err := g.handle(ctx, nc, "query.projects", projectsRaw); err != nil {
		t.Fatal(err)
	}
	if _, err := g.store.Nodes(); err != nil {
		t.Fatal(err)
	}
	if _, err := g.store.Pending(node, false); err != nil {
		t.Fatal(err)
	}
	g.dispatchOwnerItems(ctx)

	// Advance past both the 1 s timed cache window and SessionKeepalive (2 m).
	c.advance(sessions.SessionKeepalive + 5*time.Second)
	newActive := c.t.Unix()
	si.LastActive = newActive
	si.HarnessActivity = newActive
	heartbeatRaw, _ := json.Marshal(protocol.SessionUpsert{Session: si})

	// Hold the single writer connection and stall every SQLite statement that
	// reaches the database.
	writerConn, err := g.store.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	released := false
	releaseAll := func() {
		if !released {
			released = true
			g.store.connector.SetObserver(nil)
			close(release)
			writerConn.Close()
		}
	}
	t.Cleanup(releaseAll)

	var sqlCalls atomic.Int64
	g.store.connector.SetObserver(func(st sqlitecache.Statement) {
		sqlCalls.Add(1)
		timer := time.NewTimer(10 * time.Second)
		defer timer.Stop()
		select {
		case <-release:
		case <-timer.C:
		}
	})

	callWithLimit := func(name string, fn func() error) {
		t.Helper()
		start := time.Now()
		done := make(chan error, 1)
		go func() { done <- fn() }()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("%s failed: %v", name, err)
			}
			if d := time.Since(start); d > 200*time.Millisecond {
				t.Errorf("%s took %s (> 200ms)", name, d)
			}
		case <-time.After(200 * time.Millisecond):
			t.Errorf("%s blocked > 200ms (sqlCalls=%d)", name, sqlCalls.Load())
		}
	}

	callWithLimit("query.agents", func() error {
		_, err := g.handle(ctx, nc, "query.agents", agentsRaw)
		return err
	})
	callWithLimit("query.projects", func() error {
		_, err := g.handle(ctx, nc, "query.projects", projectsRaw)
		return err
	})
	callWithLimit("session.upsert heartbeat", func() error {
		_, err := g.handle(ctx, nc, "session.upsert", heartbeatRaw)
		return err
	})
	seenAt := c.t
	callWithLimit("SetNodeSeen", func() error {
		return g.store.SetNodeSeen(node, seenAt)
	})
	callWithLimit("dispatchOwnerItems", func() error {
		g.dispatchOwnerItems(ctx)
		return nil
	})
	callWithLimit("Store.Pending", func() error {
		_, err := g.store.Pending(node, false)
		return err
	})

	// While still stalled, memory views reflect the new heartbeat timestamp.
	if res, err := g.store.Agents(protocol.QueryAgents{}); err == nil {
		if len(res) != 1 || res[0].LastActive != newActive {
			t.Errorf("agents view while stalled did not reflect new LastActive=%d: %+v", newActive, res)
		}
	}
	if nodes, err := g.store.Nodes(); err == nil {
		if len(nodes) != 1 || nodes[0].LastSeen != seenAt.Unix() {
			t.Errorf("nodes view while stalled did not reflect new LastSeen=%d: %+v", seenAt.Unix(), nodes)
		}
	}

	if n := sqlCalls.Load(); n != 0 {
		t.Errorf("expected 0 SQLite calls during stall, got %d", n)
	}

	// Once the disk recovers, the write-behind updates must reach SQLite.
	releaseAll()
	deadline := time.Now().Add(2 * time.Second)
	for {
		var dbLastActive, dbNodeSeen int64
		err1 := g.store.db.QueryRow(`SELECT last_active FROM sessions WHERE node_id=?`, node).Scan(&dbLastActive)
		err2 := g.store.db.QueryRow(`SELECT seen_at FROM nodes WHERE id=?`, node).Scan(&dbNodeSeen)
		if err1 == nil && err2 == nil && dbLastActive == newActive*int64(time.Second) && dbNodeSeen == seenAt.UnixNano() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("write-behind did not flush: last_active=%d (want %d, err=%v), seen_at=%d (want %d, err=%v)",
				dbLastActive, newActive*int64(time.Second), err1, dbNodeSeen, seenAt.UnixNano(), err2)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Our own heartbeat flush must not have invalidated the cached reads.
	postFlushSQL := statementsRun(g.store, func() {
		if _, err := g.handle(ctx, nc, "query.agents", agentsRaw); err != nil {
			t.Errorf("post-flush query.agents: %v", err)
		}
		if _, err := g.handle(ctx, nc, "query.projects", projectsRaw); err != nil {
			t.Errorf("post-flush query.projects: %v", err)
		}
	})
	if len(postFlushSQL) != 0 {
		t.Errorf("heartbeat flush invalidated cached reads: ran %d SQL statement(s): %v", len(postFlushSQL), postFlushSQL)
	}
}
