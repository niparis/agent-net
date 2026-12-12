package gateway

import (
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// BenchmarkEffectiveCharter reads the effective charter of one agent in a
// repo, and of a list of agents, with values at all three levels.
func BenchmarkEffectiveCharter(b *testing.B) {
	s := typedStore(b)
	for _, q := range []protocol.CharterSetRequest{
		{Level: "global", Attr: "rules", Value: "global taste"},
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
		if _, err := s.EffectiveCharter("demo", "demo"); err != nil {
			b.Fatal(err)
		}
	}
}
