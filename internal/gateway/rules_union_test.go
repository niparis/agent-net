package gateway

import (
	"testing"

	"github.com/niparis/agent-net/internal/protocol"
)

// Rules from every level join, and a line said twice is kept once.
func TestRulesUnionAcrossLevels(t *testing.T) {
	t.Parallel()
	s := typedStore(t)
	for _, q := range []protocol.CharterSetRequest{
		{Level: "global", Attr: "rules", Value: "Merge only on green CI; Ask the lead first"},
		{Level: "repo", Node: "demo", Attr: "rules", Value: "Use plain English\nAsk the lead first"},
		{Level: "agent", Node: "demo", Attr: "rules", Value: "Keep commits small"},
	} {
		if err := s.SetLevelCharter(q, "owner", false); err != nil {
			t.Fatal(err)
		}
	}
	c, err := s.EffectiveCharter("demo", "demo")
	if err != nil {
		t.Fatal(err)
	}
	want := "Merge only on green CI; Ask the lead first; Use plain English; Keep commits small"
	if c.Rules != want {
		t.Fatalf("rules = %q, want %q", c.Rules, want)
	}
	if c.Sources == nil || len((*c.Sources)["rules"]) != 3 {
		t.Fatalf("rule sources: %+v", c.Sources)
	}
}
