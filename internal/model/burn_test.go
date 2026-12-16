package model

import (
	"strings"
	"testing"
	"time"

	"github.com/niparis/agent-net/internal/protocol"
)

// burnQuotas is a codex window that is percent used with five workers burning
// 600k tokens each, the shape protocol's own burn tests use.
func burnQuotas(percent float64) *protocol.Quotas {
	now := time.Unix(2_000_000, 0)
	var runs []protocol.BurnRun
	for i := 0; i < 5; i++ {
		runs = append(runs, protocol.BurnRun{StartedAt: now.Add(-20 * time.Minute).Unix(), Tokens: 600_000})
	}
	runs = append(runs,
		protocol.BurnRun{StartedAt: now.Add(-9 * time.Hour).Unix(), EndedAt: now.Add(-9*time.Hour + 30*time.Minute).Unix(), Tokens: 1},
		protocol.BurnRun{StartedAt: now.Add(-8 * time.Hour).Unix(), EndedAt: now.Add(-8*time.Hour + 30*time.Minute).Unix(), Tokens: 1})
	return &protocol.Quotas{
		GeneratedAt: now.Unix(),
		Providers: []protocol.QuotaProvider{{Provider: "codex", Windows: []protocol.QuotaWindow{
			{ID: "five_hour", Kind: "five_hour", PercentUsed: percent, ResetsAt: now.Add(2 * time.Hour).Unix()},
		}}},
		Burn: &protocol.QuotaBurnSet{Now: now.Unix(), ByProvider: map[string]protocol.QuotaBurn{"codex": {Runs: runs}}},
	}
}

// The prices view reads the burn through ProviderBurnHold, so it must hold a
// provider that is burning out and leave one with room alone.
func TestProviderBurnHold(t *testing.T) {
	reason, hold := ProviderBurnHold(burnQuotas(60), "codex")
	if !hold || !strings.Contains(reason, "five_hour") {
		t.Fatalf("burning provider: got (%q, %v), want a hold that names the window", reason, hold)
	}
	if reason, hold := ProviderBurnHold(burnQuotas(5), "codex"); hold {
		t.Fatalf("provider with room was held: %q", reason)
	}
}
