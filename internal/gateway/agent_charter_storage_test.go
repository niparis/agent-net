package gateway

import (
	"path/filepath"
	"testing"
)

func TestAgentCharterMigrationReopen(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "gateway.db")
	for i := 0; i < 2; i++ {
		s, err := OpenStore(path)
		if err != nil {
			t.Fatal(err)
		}
		var count int
		if err := s.db.QueryRow(`SELECT count(*) FROM charter_values WHERE level='agent'`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		// Only the CTO's default charter is there, seeded once (decision 0159).
		if count != len(ctoDefaultCharter) {
			t.Fatalf("agent charter starts with %d rows, want the %d CTO defaults", count, len(ctoDefaultCharter))
		}
		if err := s.db.QueryRow(`SELECT count(*) FROM graph_history WHERE type='agent_charter' AND node='cto'`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != len(ctoDefaultCharter) {
			t.Fatalf("agent charter history starts with %d rows, want the %d CTO defaults", count, len(ctoDefaultCharter))
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAgentCharterHistory(t *testing.T) {
	t.Parallel()
	r := newDeliveryRig(t)
	historyRows := func() int {
		var n int
		if err := r.s.db.QueryRow(`SELECT count(*) FROM graph_history WHERE type='agent_charter' AND node='demo' AND attr='purpose'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := historyRows()
	for _, value := range []string{"first", "second", ""} {
		if err := r.s.SetAgentCharter("demo", "purpose", value, "owner"); err != nil {
			t.Fatal(err)
		}
	}
	// Each change is one graph_history row.
	if got := historyRows() - before; got != 3 {
		t.Fatalf("graph history rows for 3 changes: %d", got)
	}
	var count int
	if err := r.s.db.QueryRow(`SELECT count(*) FROM charter_values WHERE level='agent' AND scope='demo'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("current %d: %v", count, err)
	}
}
