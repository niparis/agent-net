package gateway

import (
	"encoding/json"
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
	"github.com/niparis/agent-net/internal/settings"
)

// TestFreshStoreHasNoCompactionValues proves a fresh install starts with no
// stored compaction value and revision 0. The CTO's 50 lives in code, not in
// the database, until the owner stores a value.
func TestFreshStoreHasNoCompactionValues(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	snap, err := s.SettingsSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if snap.Revision != 0 {
		t.Fatalf("revision=%d, want 0", snap.Revision)
	}
	var stored int
	if err := s.db.QueryRow(`SELECT count(*) FROM setting_values WHERE key IN ('sessions.compaction_threshold_percent','sessions.cache_window_seconds')`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != 0 {
		t.Fatalf("fresh store has %d stored compaction values, want 0", stored)
	}
	if got := snap.Int("sessions.compaction_threshold_percent", settings.Where{}); got != 80 {
		t.Fatalf("network threshold=%d, want the recipe default 80", got)
	}
}

func TestCompactionThresholdTeamAndAgentLevels(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	for _, q := range []string{
		`INSERT INTO agents(id,display_name,role,created_at,updated_at,tombstone) VALUES('shop-lead','shop-lead','',0,0,0)`,
		`INSERT INTO repos(id,display_name,created_at,updated_at,lead_agent_id,team_id) VALUES('shop','shop',0,0,'shop-lead','forge')`,
		`INSERT INTO teams(id,name,created_at,updated_at) VALUES('forge','forge',0,0)`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	value := func(v string) json.RawMessage { return json.RawMessage(v) }
	if _, err := s.WriteSettings([]protocol.SettingsChange{
		{Key: "sessions.compaction_threshold_percent", Level: "network", Scope: "network", Value: value("80")},
		{Key: "sessions.compaction_threshold_percent", Level: "team", Scope: "forge", Value: value("60")},
		{Key: "sessions.compaction_threshold_percent", Level: "agent", Scope: "shop-lead", Value: value("50")},
	}, "owner", "compaction policy"); err != nil {
		t.Fatal(err)
	}
	snap, err := s.SettingsSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if got := snap.Int("sessions.compaction_threshold_percent", settings.Where{Repo: "shop"}); got != 50 {
		t.Fatalf("repo threshold=%d, want the agent value 50", got)
	}
	if got := snap.Int("sessions.compaction_threshold_percent", settings.Where{Repo: "shop", Agent: "other"}); got != 60 {
		t.Fatalf("team threshold=%d, want 60", got)
	}
}

func TestCompactionShippedDefaults(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	snap, err := s.SettingsSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	// The settings layer ships 80 for every agent. The daemon applies the
	// CTO's own 50 when no level stores a threshold.
	if got := snap.Int("sessions.compaction_threshold_percent", settings.Where{Agent: "cto"}); got != 80 {
		t.Fatalf("recipe threshold=%d, want 80", got)
	}
	if got := snap.Int("sessions.compaction_threshold_percent", settings.Where{}); got != 80 {
		t.Fatalf("network threshold=%d, want 80", got)
	}
	// The old idle window was never set explicitly here, so the shipped
	// per-provider defaults stay: Claude Code keeps its hour-long cache and
	// every other provider keeps the 5-minute one.
	windows := snap.Map("sessions.cache_window_seconds", settings.Where{})
	if windows["anthropic"] != 3600 || windows["default"] != 300 {
		t.Fatalf("cache windows=%v, want anthropic 3600 and default 300", windows)
	}
}

func TestSettingsLastCompactedSessionNote(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	n, _, err := s.CreateNode("test", "linux")
	if err != nil {
		t.Fatal(err)
	}
	in := protocol.SessionInfo{Harness: "claude", NativeID: "test", Status: "idle", LastCompactedAt: 1700000000, LastCompactedReason: "fill 82%"}
	id, err := s.UpsertSession(n, in)
	if err != nil {
		t.Fatal(err)
	}
	a, ok, err := s.Agent(id)
	if err != nil || !ok || a.LastCompactedAt != in.LastCompactedAt || a.LastCompactedReason != in.LastCompactedReason {
		t.Fatalf("note round trip: %+v %v", a, err)
	}
	in.LastCompactedAt, in.LastCompactedReason = 0, ""
	in.Status = "busy"
	if _, err := s.UpsertSession(n, in); err != nil {
		t.Fatal(err)
	}
	a, _, err = s.Agent(id)
	if err != nil || a.LastCompactedAt != 0 || a.LastCompactedReason != "" {
		t.Fatalf("clear note: %+v %v", a, err)
	}
}
