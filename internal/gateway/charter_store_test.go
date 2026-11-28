package gateway

import (
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// restoreOldCharterTables puts the store back in the layout before the charter
// tables merged, so a test can replay a shipped migration step that reads
// graph_charter or agent_charter. Replaying the merge afterwards moves the rows
// forward again.
func restoreOldCharterTables(t testing.TB, s *Store) {
	t.Helper()
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS graph_charter (node TEXT NOT NULL, attr TEXT NOT NULL, value TEXT NOT NULL, updated_at INTEGER NOT NULL, updated_by TEXT NOT NULL, PRIMARY KEY(node, attr))`,
		`CREATE TABLE IF NOT EXISTS agent_charter (agent_id TEXT NOT NULL, attr TEXT NOT NULL, value TEXT NOT NULL, updated_at INTEGER NOT NULL, updated_by TEXT NOT NULL, PRIMARY KEY(agent_id, attr))`,
		`INSERT OR IGNORE INTO graph_charter SELECT scope,attr,value,updated_at,updated_by FROM charter_values WHERE level='repo'`,
		`INSERT OR IGNORE INTO agent_charter SELECT scope,attr,value,updated_at,updated_by FROM charter_values WHERE level='agent'`,
		`DELETE FROM charter_values WHERE level IN ('repo','agent')`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

// BenchmarkEffectiveCharter reads the effective charter of one agent in a
// repo in a team, and of a list of agents, with values at all four levels.
func BenchmarkEffectiveCharter(b *testing.B) {
	s := teamStore(b)
	owner := protocol.GraphRef{Kind: "agent", ID: "demo"}
	if err := s.WriteTeam(protocol.TeamWrite{Action: "create", ID: "alpha", Name: "Alpha", Purpose: "Team purpose", Owner: &owner}, "owner"); err != nil {
		b.Fatal(err)
	}
	if err := s.WriteTeam(protocol.TeamWrite{Action: "membership", ID: "alpha", Member: &protocol.GraphRef{Kind: "repo", ID: "demo"}}, "owner"); err != nil {
		b.Fatal(err)
	}
	for _, q := range []protocol.CharterSetRequest{
		{Level: "global", Attr: "rules", Value: "global taste"},
		{Level: "team", Node: "alpha", Attr: "refuses", Value: "delete backups"},
		{Level: "repo", Node: "demo", Attr: "refuses", Value: "production"},
		{Level: "repo", Node: "demo", Attr: "maturity", Value: "growing"},
		{Level: "agent", Node: "demo", Attr: "refuses", Value: "secrets"},
		{Level: "agent", Node: "demo", Attr: "accepts", Value: "fixes"},
	} {
		if err := s.SetLevelCharter(q, "owner", false); err != nil {
			b.Fatal(err)
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := s.EffectiveCharter("demo", "demo", ""); err != nil {
			b.Fatal(err)
		}
	}
}
