package gateway

import (
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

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
