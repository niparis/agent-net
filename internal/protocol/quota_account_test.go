package protocol

import (
	"strings"
	"testing"
	"time"
)

const agyQuotaFailure = "Antigravity result ERROR error: Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 160h24m5s."

func TestAccountQuotaBlockFailureCountsAsInfra(t *testing.T) {
	if got := WorkerOutcomeDetail(StopRunFailed, "", nil, agyQuotaFailure); got != OutcomeInfra {
		t.Fatalf("outcome %q, want %q", got, OutcomeInfra)
	}
}

func TestWithQuotaBlocksRefusesEveryAgyModel(t *testing.T) {
	now := time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)
	reset := now.Add(160 * time.Hour)
	blocks := []QuotaBlock{{Provider: "agy", Until: reset, Recorded: now}}
	reading := &Quotas{Providers: []QuotaProvider{{Provider: "agy", Windows: []QuotaWindow{{ID: "gemini_argon_weekly", PercentUsed: 10}, {ID: "claude_gpt_weekly", PercentUsed: 10}}}}}
	for name, q := range map[string]*Quotas{
		"with a reading":     reading,
		"without a reading":  nil,
		"with a stale agy":   {Providers: []QuotaProvider{{Provider: "agy", Stale: true}}},
		"with an agy error":  {Providers: []QuotaProvider{{Provider: "agy", Error: "cannot read"}}},
		"with other readers": {Providers: []QuotaProvider{{Provider: "claude", Windows: []QuotaWindow{{ID: "seven_day", PercentUsed: 50}}}}},
	} {
		got := WithQuotaBlocks(q, blocks, now)
		for _, model := range []string{"gemini-4-argon-high", "claude-opus-5-5-high", "gpt-6-agy", ""} {
			msg := QuotaRefusal(got, "agy", model)
			want := "agy quota used up until 2026-11-11 04:00 UTC"
			if !strings.Contains(msg, want) || !strings.Contains(msg, "pick another harness") {
				t.Errorf("%s, %q: refusal %q", name, model, msg)
			}
		}
		if QuotaRefusal(got, "claude", "claude-opus-5-5") != "" {
			t.Errorf("%s: claude refused too", name)
		}
	}
	if len(reading.Providers[0].Windows) != 2 {
		t.Fatal("WithQuotaBlocks changed the reading it was given")
	}
	// The block ends at the reset time.
	if msg := QuotaRefusal(WithQuotaBlocks(reading, blocks, reset), "agy", "gemini-4-argon-high"); msg != "" {
		t.Fatalf("refusal after the reset: %q", msg)
	}
	// The picker skips agy while the block holds.
	_, _, _, blocked := workerQuotaRoom(WithQuotaBlocks(reading, blocks, now), "agy", "claude-opus-5-5-high")
	if !blocked {
		t.Fatal("picker still offers agy")
	}
}

func TestPerFamilyAgyWindowBlocksOnlyThatFamily(t *testing.T) {
	q := &Quotas{Providers: []QuotaProvider{{Provider: "agy", Windows: []QuotaWindow{{ID: "gemini_argon_weekly", Exhausted: true}, {ID: "claude_gpt_weekly", PercentUsed: 10}}}}}
	if QuotaRefusal(q, "agy", "gemini-4-argon-high") == "" {
		t.Fatal("argon not refused")
	}
	for _, model := range []string{"claude-opus-5-5-high", "gemini-4-flash"} {
		if msg := QuotaRefusal(q, "agy", model); msg != "" {
			t.Errorf("%s refused: %q", model, msg)
		}
	}
}

const codexQuotaFailure = "You've hit your usage limit. Upgrade to Pro (https://chatgpt.com/explore/pro), visit https://chatgpt.com/codex/settings/usage to purchase more credits or try again at 3:39 AM."

const alibabaQuotaFailure = "Your token-plan 1-month quota has been exhausted. The quota will reset at 12-11 16:00:00 UTC."

// An OpenCode run on the Alibaba token plan that reports its monthly quota
// blocks the alibaba provider until the reset date the message names.
func TestAccountQuotaBlockOpenCodeMonthlyQuota(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 20, 0, 0, time.UTC)
	provider, wait, ok := AccountQuotaBlockAt("opencode", "alibaba-token-plan/qwen3-max", alibabaQuotaFailure, now)
	if want := time.Date(2026, 12, 11, 16, 0, 0, 0, time.UTC).Sub(now); !ok || provider != "alibaba" || wait != want {
		t.Fatalf("got %q %v %v, want alibaba %v", provider, wait, ok, want)
	}
	// A pay-per-use model names no quota provider, so the run blocks nothing.
	if _, _, ok := AccountQuotaBlockAt("opencode", "opencode/big-pickle", alibabaQuotaFailure, now); ok {
		t.Fatal("blocked a pay-per-use provider")
	}
	// A short rate limit is not an account block.
	if _, _, ok := AccountQuotaBlockAt("opencode", "alibaba-token-plan/qwen3-max", "rate limit exceeded, try again in 30s", now); ok {
		t.Fatal("blocked on a rate limit")
	}
}
