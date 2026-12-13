package gateway

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

func TestSessionCountsSplitOnlineRecentAndOld(t *testing.T) {
	t.Parallel()
	s, clk := newTestStore(t)
	n, _, err := s.CreateNode("h1", "linux")
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	for _, name := range []string{"old", "recent", "live", "live2"} {
		id, err := s.UpsertSession(n, protocol.SessionInfo{Harness: "claude", NativeID: name, Name: name})
		if err != nil {
			t.Fatal(err)
		}
		ids[name] = id
	}
	// "old" went offline 3 days ago, "recent" 2 hours ago.
	clk.advance(-72 * time.Hour)
	if err := s.SetSessionOffline(n, ids["old"]); err != nil {
		t.Fatal(err)
	}
	clk.advance(70 * time.Hour)
	if err := s.SetSessionOffline(n, ids["recent"]); err != nil {
		t.Fatal(err)
	}
	clk.advance(2 * time.Hour)
	c, err := s.SessionCounts(24 * time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if c.Online != 2 || c.Offline24h != 1 || c.OfflineTotal != 2 {
		t.Errorf("counts = %+v", c)
	}
}

func TestSessionCountsOfAnEmptyGateway(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	c, err := s.SessionCounts(24 * time.Hour)
	if err != nil || c != (protocol.SessionCounts{}) {
		t.Errorf("counts = %+v, %v", c, err)
	}
}

func TestCleanUsageBoundsWhatANodeSends(t *testing.T) {
	t.Parallel()
	rep := protocol.UsageReport{Machine: protocol.MachineUsage{CPU: 250, CPUAvg: -3, Load: [3]float64{math.NaN(), 1, -1}},
		TestSlot: &protocol.TestSlotUsage{HeldBy: strings.Repeat("x", 100), HeldByName: strings.Repeat("y", 100), Parallel: -4}}
	for i := 0; i < maxUsageTrees+10; i++ {
		rep.Trees = append(rep.Trees, protocol.TreeUsage{PID: i, CPU: -5, Harness: "a-very-long-harness-name-that-goes-on", Sessions: make([]string, maxUsageSessions+5)})
	}
	for i := 0; i < 30; i++ {
		rep.TestSlot.Queued = append(rep.TestSlot.Queued, protocol.TestSlotWaiter{SessionID: strings.Repeat("z", 100), Name: strings.Repeat("w", 100)})
	}
	got := cleanUsage(rep)
	if got.Machine.CPU != 100 || got.Machine.CPUAvg != 0 || got.Machine.Load[0] != 0 || got.Machine.Load[2] != 0 {
		t.Errorf("machine = %+v", got.Machine)
	}
	if len(got.Trees) != maxUsageTrees || len(got.Trees[0].Sessions) != maxUsageSessions || got.Trees[0].CPU != 0 || len(got.Trees[0].Harness) > 20 {
		t.Errorf("trees were not bounded: %d, %d sessions", len(got.Trees), len(got.Trees[0].Sessions))
	}
	if got.TestSlot == nil || got.TestSlot.Parallel != 1 || len(got.TestSlot.HeldBy) > 80 || len(got.TestSlot.HeldByName) > 80 || len(got.TestSlot.Queued) != 20 || len(got.TestSlot.Queued[0].Name) > 80 {
		t.Errorf("test slot was not bounded: %+v", got.TestSlot)
	}
	if empty := cleanUsage(protocol.UsageReport{}); empty.Trees == nil {
		t.Error("trees should be an empty list, not null")
	}
}

func TestConsoleHeaderCountsMatchVisibleSessions(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	n, _, err := s.CreateNode("fixture", "linux")
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{"claude", "owner", "codex"} {
		if _, err := s.UpsertSession(n, protocol.SessionInfo{Harness: h, NativeID: h}); err != nil {
			t.Fatal(err)
		}
	}
	agents, err := s.Agents(protocol.QueryAgents{})
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.SessionCounts(time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(c)
	var fields map[string]any
	json.Unmarshal(raw, &fields)
	if fields["console_sessions"] != float64(len(agents)) {
		t.Fatalf("console count=%v want=%d", fields["console_sessions"], len(agents))
	}
}
